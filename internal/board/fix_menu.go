package board

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/datapointchris/gotermboard"

	"github.com/datapointchris/prs/internal/config"
	"github.com/datapointchris/prs/internal/pullrequests"
)

// blocker is what keeps GitHub from merging a pull request as it stands, as the fix menu names
// it. Those defined from config are the kinds a merge fix names in its blockers and receives in
// {blocker}.
type blocker string

const (
	conflictsBlocker     blocker = config.Conflicts
	behindBlocker        blocker = config.Behind
	failingChecksBlocker blocker = config.FailingChecks
	draftBlocker         blocker = config.Draft
	// computingBlocker is a merge state GitHub has not worked out yet.
	computingBlocker blocker = "unknown"
	// heldBlocker is a block no fix here reaches: a required review, or a required check still
	// running.
	heldBlocker blocker = "held"
)

// blockerOf is what keeps GitHub from merging the pull request as it stands, as mergeMeanings
// says of its merge state, and empty where m merges it: its merge state is ready, GitHub merges
// it with checks still running, or its host reports no merge state.
func blockerOf(pr pullrequests.PullRequest) blocker {
	if pr.MergeStateStatus == nil {
		return ""
	}
	state := mergeMeanings[mergeStateOf(pr)]
	if state.checksBlock && checkMeaning(pr.Checks).failed {
		return failingChecksBlocker
	}
	return state.blocker
}

// The fix menu's own keys. A choice's key is the one the menu offers it on, whatever kind of
// blocker it is for, so no merge fix may take one. Each is declared through menuKey, so
// menuKeys holds every key a choice can take.
var (
	resolveKey     = menuKey("n")
	closeKey       = menuKey("x")
	updateKey      = menuKey("u")
	logKey         = menuKey("l")
	rerunKey       = menuKey("r")
	readyKey       = menuKey("r")
	mergeAnywayKey = menuKey("m")
	abortKey       = menuKey("a")
	pushKey        = menuKey("p")
)

// menuKeys is each key the fix menu offers a choice of its own on, once, in the order declared.
var menuKeys []string

// menuKey declares key as one the fix menu offers a choice on, and is key.
func menuKey(key string) string {
	if !slices.Contains(menuKeys, key) {
		menuKeys = append(menuKeys, key)
	}
	return key
}

// RefusedFix says why a merge fix cannot have its key, and is nil where the key is free: one the
// fix menu offers a choice of its own on, or one that closes the menu.
func RefusedFix(fix config.MergeFix) error {
	if slices.Contains(menuKeys, fix.Key) || fix.Key == "esc" || fix.Key == "ctrl+c" {
		return fmt.Errorf("key %q is the fix menu's own, and it keeps %s and esc", fix.Key, strings.Join(menuKeys, " "))
	}
	return nil
}

// fixFrom is what opened the fix menu.
type fixFrom struct {
	// merge is m, so a pull request that reads ready once read again asks to merge.
	merge bool
	// refusal is what the host said refusing a merge, which the menu opens with.
	refusal string
}

// fixMenu is what the menu is drawn from: the pull request as it was just read, its detail, for
// a conflict what the checkout here says of it, and the worktree the menu merges the base into
// the head in, nil where there is no checkout.
type fixMenu struct {
	from      fixFrom
	pr        pullrequests.PullRequest
	detail    *pullrequests.Detail
	conflicts conflicts
	worktree  *pullrequests.CatchUpWorktree
	// left says the worktree is there, from an earlier n, and catchUp where a merge in it stands.
	left    bool
	catchUp pullrequests.CatchUp
}

// conflicts is what the checkout here says of a conflict: the files it is in, or why git could
// not name them.
type conflicts struct {
	files []string
	fault string
}

// fixChoice is one choice of the fix menu: its key, what it does, and what it runs.
type fixChoice struct {
	key, label string
	run        func(m *gotermboard.Model) tea.Cmd
}

// fix is f: the fix menu for what keeps the pull request from merging, once it is read again,
// so a row the list shows ready still offers to remove a worktree an earlier n left.
func (b *Board) fix(m *gotermboard.Model, pr pullrequests.PullRequest) tea.Cmd {
	switch why := b.refusal(pr); {
	case why != "":
		m.Say(refused(pr, "fix", why).Error())
	case pr.MergeStateStatus == nil:
		m.Say(fmt.Sprintf("%s reports no merge state for %s #%d, so prs has no fix to offer for it", pr.Provider, pr.Slug, pr.Number))
	default:
		return b.readThenFix(m, pr, fixFrom{})
	}
	return nil
}

// readThenFix reads the pull request again, waiting out a merge state GitHub is still working
// out, then opens the fix menu on what that read says. Where the read says it conflicts and its
// repo is checked out here, the conflicting files are named before anything is checked out.
// Whatever it says, a worktree an earlier n left is found.
func (b *Board) readThenFix(m *gotermboard.Model, pr pullrequests.PullRequest, from fixFrom) tea.Cmd {
	provider, err := pullrequests.ProviderOf(pr.Provider)
	if err != nil {
		m.Say(err.Error())
		return nil
	}
	ref := pullrequests.Reference{Provider: pr.Provider, Slug: pr.Slug, Number: pr.Number}
	menu := fixMenu{from: from}
	return b.start(work{
		pr:    pr,
		doing: fmt.Sprintf("reading %s #%d again", pr.Slug, pr.Number),
		run: func(ctx context.Context) error {
			fresh, detail, err := readMergeState(ctx, provider, ref)
			if err != nil {
				return err
			}
			menu.pr, menu.detail = pullrequests.Finish([]pullrequests.PullRequest{fresh}, b.repos, time.Now())[0], detail
			target, err := pullrequests.LocalDiffOf(ctx, menu.pr)
			if err == nil {
				w := pullrequests.CatchUpWorktreeAt(b.worktreeRoot, target, menu.pr.Branch)
				menu.worktree, menu.left, menu.catchUp = &w, w.Left(ctx), w.State(ctx)
			}
			if blockerOf(menu.pr) == conflictsBlocker {
				menu.conflicts = conflictsOf(ctx, target, err)
			}
			return nil
		},
		done: func(m *gotermboard.Model) tea.Cmd { return b.openFixMenu(m, menu) },
		failed: func(m *gotermboard.Model, err error) tea.Cmd {
			said := err.Error()
			if from.refusal != "" {
				said = fmt.Sprintf("%s. Reading #%d again to offer a fix failed: %s", from.refusal, pr.Number, said)
			}
			m.Say(said)
			return nil
		},
	})
}

// conflictsOf is what the checkout here says of the pull request's conflict with its base,
// after fetching both, as d does, or why there is no checkout to ask.
func conflictsOf(ctx context.Context, target pullrequests.LocalDiff, local error) conflicts {
	if local != nil {
		return conflicts{fault: local.Error()}
	}
	if _, err := pullrequests.Fetch(ctx, target); err != nil {
		return conflicts{fault: err.Error()}
	}
	files, err := pullrequests.ConflictingFiles(ctx, target)
	if err != nil {
		return conflicts{fault: err.Error()}
	}
	return conflicts{files: files}
}

// openFixMenu asks which fix to run for what keeps the menu's pull request from merging, after
// what the host said where a merge was refused. A pull request that reads ready asks to merge
// where m opened the menu, offers what a worktree an earlier n left needs where f did, and
// otherwise says so. A blocker with nothing to offer says why.
func (b *Board) openFixMenu(m *gotermboard.Model, menu fixMenu) tea.Cmd {
	pr := menu.pr
	kind := blockerOf(pr)
	if kind == "" {
		ready := fmt.Sprintf("GitHub reads %s #%d as %s now, which needs no fix; m merges it", pr.Slug, pr.Number, stateMeaning(pr, "").word)
		switch {
		case menu.from.refusal != "":
			m.Say(menu.from.refusal)
		case menu.from.merge:
			return b.askMerge(m, pr)
		case menu.left:
			b.askFix(m, pr, []gotermboard.Line{{gotermboard.C(ready+".", gotermboard.Bold)}, {gotermboard.C(leftLine(menu), "")}},
				b.leftChoices(pr, menu), fmt.Sprintf("left %s as it is", homeAsTilde(menu.worktree.Path)))
		default:
			m.Say(ready)
		}
		return nil
	}
	about, choices := b.fixesFor(kind, menu)
	if len(choices) == 0 {
		m.Say(strings.Join(slices.Concat([]string{menu.from.refusal}, about), " "))
		return nil
	}
	var listing []gotermboard.Line
	if menu.from.refusal != "" {
		listing = append(listing, gotermboard.Line{gotermboard.C(menu.from.refusal, gotermboard.Red)})
	}
	for i, line := range about {
		code := ""
		if i == 0 {
			code = gotermboard.Bold
		}
		listing = append(listing, gotermboard.Line{gotermboard.C(line, code)})
	}
	b.askFix(m, pr, listing, choices, fmt.Sprintf("did nothing to %s #%d", pr.Slug, pr.Number))
	return nil
}

// askFix asks which of choices to run on the pull request, under listing, and says left on esc.
// Two choices on one key would leave the second unreachable, so it names them rather than ask.
func (b *Board) askFix(m *gotermboard.Model, pr pullrequests.PullRequest, listing []gotermboard.Line, choices []fixChoice, left string) {
	asked := make([]gotermboard.Choice, len(choices))
	for i, choice := range choices {
		if at := slices.IndexFunc(choices[:i], func(c fixChoice) bool { return c.key == choice.key }); at >= 0 {
			m.Say(fmt.Sprintf("the fix menu of %s #%d offers %s for both %q and %q, so it opens on neither", pr.Slug, pr.Number, choice.key, choices[at].label, choice.label))
			return
		}
		asked[i] = gotermboard.Choice{Key: choice.key, Label: choice.label}
	}
	m.Ask(gotermboard.Question{
		Listing: listing,
		Text:    fmt.Sprintf("fix %s #%d — %s?", pr.Slug, pr.Number, pr.Title),
		Choices: asked,
		Answer: func(key string) tea.Cmd {
			at := slices.IndexFunc(choices, func(choice fixChoice) bool { return choice.key == key })
			return choices[at].run(m)
		},
		Cancel: func() tea.Cmd {
			m.Say(left)
			return nil
		},
	})
}

// fixesFor is what the menu says of the blocker, a line each, the first leading, and the choices
// it offers for it: its own, then the config's fixes for that kind, then pushing or removing a
// worktree an earlier n left.
func (b *Board) fixesFor(kind blocker, menu fixMenu) ([]string, []fixChoice) {
	pr := menu.pr
	provider, _ := pullrequests.ProviderOf(pr.Provider)
	var about []string
	var choices []fixChoice
	worktree := ""
	if menu.catchUp != pullrequests.NoCatchUp {
		worktree = menu.worktree.Path
	}
	switch kind {
	case conflictsBlocker:
		about, choices = b.conflictFixes(menu)
	case behindBlocker:
		about = []string{fmt.Sprintf("Its branch is behind %s, and GitHub refuses the merge until it holds %s's newest commits.", pr.Base, pr.Base)}
		if provider.UpdateBranch != nil {
			argv, inCheckout := provider.UpdateBranch(pr)
			choices = append(choices, fixChoice{
				key: updateKey, label: fmt.Sprintf("update the branch: %s merges %s into it on GitHub, and its checks run again", commandWords(argv), pr.Base),
				run: func(*gotermboard.Model) tea.Cmd {
					return b.hostVerb(pr, argv, inCheckout, "update", fmt.Sprintf("merging %s into the branch of %s #%d on GitHub", pr.Base, pr.Slug, pr.Number),
						fmt.Sprintf("merged %s into the branch of %s #%d on GitHub, so its checks run again", pr.Base, pr.Slug, pr.Number))
				},
			})
		}
	case failingChecksBlocker:
		about, choices = b.checkFixes(pr, menu.detail, provider)
	case draftBlocker:
		about = []string{"It is a draft, which GitHub does not merge."}
		if provider.Ready != nil {
			argv, inCheckout := provider.Ready(pr)
			choices = append(choices, fixChoice{
				key: readyKey, label: fmt.Sprintf("ready for review: %s takes it out of draft", commandWords(argv)),
				run: func(*gotermboard.Model) tea.Cmd {
					return b.hostVerb(pr, argv, inCheckout, "mark ready", fmt.Sprintf("marking %s #%d ready for review", pr.Slug, pr.Number),
						fmt.Sprintf("marked %s #%d ready for review", pr.Slug, pr.Number))
				},
			})
		}
	case computingBlocker:
		about = []string{fmt.Sprintf("GitHub is still working out whether %s #%d merges; f reads it again.", pr.Slug, pr.Number)}
	case heldBlocker:
		about = []string{fmt.Sprintf("GitHub blocks merging %s #%d for something no fix here reaches. Its review reads %s and its checks %s, so a required review, or a required check still running, holds it.",
			pr.Slug, pr.Number, reviewMeaning(pr.Review).word, checkMeaning(pr.Checks).word)}
	}
	choices = append(choices, b.configuredFixes(pr, kind, menu, worktree)...)
	if menu.left {
		about = append(about, leftLine(menu))
		choices = append(choices, b.leftChoices(pr, menu)...)
	}
	if kind == conflictsBlocker {
		choices = append(choices, fixChoice{key: closeKey, label: "close without merging, after asking", run: func(m *gotermboard.Model) tea.Cmd { return b.closePR(m, pr) }})
	}
	if kind == failingChecksBlocker && mergeMeanings[mergeStateOf(pr)].mergesFailing {
		choices = append(choices, fixChoice{
			key: mergeAnywayKey, label: "merge anyway: GitHub merges it with these checks failing",
			run: func(m *gotermboard.Model) tea.Cmd {
				merge, why := b.mergeOf(pr)
				if why != "" {
					m.Say(refused(pr, "merge", why).Error())
					return nil
				}
				return b.start(merge.work)
			},
		})
	}
	return about, choices
}

// leftLine is what the menu says of a worktree an earlier n left.
func leftLine(menu fixMenu) string {
	where := homeAsTilde(menu.worktree.Path)
	switch menu.catchUp {
	case pullrequests.MergeStopped:
		return fmt.Sprintf("A merge of origin/%s into it stopped on its conflicts in %s.", menu.pr.Base, where)
	case pullrequests.MergeUnpushed:
		return fmt.Sprintf("A merge of origin/%s into it waits to be pushed in %s.", menu.pr.Base, where)
	}
	return fmt.Sprintf("A worktree an earlier merge here left, with no merge under way, is in %s.", where)
}

// leftChoices are what the menu offers for a worktree an earlier n left: pushing a merge that
// was committed, and aborting a merge under way or removing the worktree.
func (b *Board) leftChoices(pr pullrequests.PullRequest, menu fixMenu) []fixChoice {
	w := *menu.worktree
	where := homeAsTilde(w.Path)
	var choices []fixChoice
	label := fmt.Sprintf("remove %s: git worktree remove, which refuses it while it holds changes", where)
	switch menu.catchUp {
	case pullrequests.MergeStopped:
		label = fmt.Sprintf("abort the merge stopped in %s: git merge --abort, then remove the worktree", where)
	case pullrequests.MergeUnpushed:
		choices = append(choices, fixChoice{key: pushKey, label: fmt.Sprintf("push the merge waiting in %s, after asking", where), run: func(*gotermboard.Model) tea.Cmd {
			return b.readPushable(pr, w)
		}})
		label = fmt.Sprintf("remove %s and the merge in it, unpushed: git worktree remove", where)
	}
	return append(choices, fixChoice{key: abortKey, label: label, run: func(*gotermboard.Model) tea.Cmd { return b.abortCatchUp(pr, w) }})
}

// conflictFixes is what the menu says of a conflict, and merging the base in to resolve in
// nvim, where its repo is checked out here, git and nvim are installed, and the head branch is
// on origin rather than in a fork, which prs pushes nothing to. A merge that was committed and
// waits to be pushed is offered p among the left worktree's choices instead.
func (b *Board) conflictFixes(menu fixMenu) ([]string, []fixChoice) {
	pr, c := menu.pr, menu.conflicts
	var about []string
	switch {
	case len(c.files) > 0:
		about = append(about, fmt.Sprintf("It conflicts with %s in %s:", pr.Base, counted(len(c.files), "file")))
		for _, file := range c.files {
			about = append(about, "    "+file)
		}
	case c.fault != "":
		about = append(about, fmt.Sprintf("It conflicts with %s, and git could not name the files here: %s.", pr.Base, strings.TrimSuffix(c.fault, ".")))
	default:
		about = append(about, fmt.Sprintf("GitHub reads it as conflicting with %s, and git merges the two cleanly here, so GitHub may not have read the newest of either yet.", pr.Base))
	}
	if pr.HeadInFork {
		about = append(about, fmt.Sprintf("Its branch %s is in a fork rather than on origin, so prs pushes no merge to it.", pr.Branch))
	}
	if menu.worktree == nil || pr.HeadInFork || menu.catchUp == pullrequests.MergeUnpushed || len(config.MissingPrograms([]string{"git", "nvim"})) > 0 {
		return about, nil
	}
	w := *menu.worktree
	label := fmt.Sprintf("resolve in nvim: merge origin/%s into it in %s, then resolve its conflicts in diffview", pr.Base, homeAsTilde(w.Path))
	if menu.catchUp == pullrequests.MergeStopped {
		label = fmt.Sprintf("resolve in nvim: open the merge stopped in %s", homeAsTilde(w.Path))
	}
	return about, []fixChoice{{key: resolveKey, label: label, run: func(m *gotermboard.Model) tea.Cmd { return b.resolve(m, pr, w) }}}
}

// checkFixes is what the menu says of failing checks, and reading or rerunning the GitHub
// Actions runs among them.
func (b *Board) checkFixes(pr pullrequests.PullRequest, detail *pullrequests.Detail, provider pullrequests.Provider) ([]string, []fixChoice) {
	names, runs := failedChecks(detail, provider)
	about := []string{"Its checks fail."}
	if len(names) > 0 {
		about = []string{fmt.Sprintf("Its checks fail: %s.", strings.Join(names, ", "))}
	}
	if len(runs) == 0 || provider.FailedLog == nil || provider.Rerun == nil {
		if len(names) > 0 {
			about = append(about, "None of them is a GitHub Actions run, so prs can neither read nor rerun them.")
		}
		return about, nil
	}
	which := "run " + strings.Join(runs, ", ")
	logArgv, _ := provider.FailedLog(pr, runs[0])
	rerunArgv, _ := provider.Rerun(pr, runs[0])
	return about, []fixChoice{
		{key: logKey, label: fmt.Sprintf("read the failing log: %s on %s, full screen", commandWords(logArgv), which), run: func(m *gotermboard.Model) tea.Cmd {
			return b.readFailingLog(pr, provider, runs)
		}},
		{key: rerunKey, label: fmt.Sprintf("rerun the failed jobs: %s on %s", commandWords(rerunArgv), which), run: func(m *gotermboard.Model) tea.Cmd {
			return b.rerunFailed(pr, provider, runs)
		}},
	}
}

// commandWords is how a fix-menu label names a host command: its client and the client's
// subcommand, such as gh run view, read from the argv the Provider builds, so a label says
// what the choice runs.
func commandWords(argv []string) string {
	return strings.Join(argv[:min(3, len(argv))], " ")
}

// failedChecks is the name of each failed check the detail holds, and each run among them, as
// the provider reads one from a check's URL, in the order they first appear.
func failedChecks(detail *pullrequests.Detail, provider pullrequests.Provider) (names, runs []string) {
	if detail == nil {
		return nil, nil
	}
	for _, check := range detail.Checks {
		if !checkMeaning(check.State).failed {
			continue
		}
		names = append(names, check.Name)
		if provider.CheckRun == nil {
			continue
		}
		if run := provider.CheckRun(check.URL); run != "" && !slices.Contains(runs, run) {
			runs = append(runs, run)
		}
	}
	return names, runs
}

// configuredFixes is each merge fix the config offers for the kind, whose programs are on
// PATH, each opening its window behind the board. worktree is where a merge stopped or waits
// to be pushed, for {worktree}.
func (b *Board) configuredFixes(pr pullrequests.PullRequest, kind blocker, menu fixMenu, worktree string) []fixChoice {
	_, runs := failedChecks(menu.detail, mustProvider(pr))
	var choices []fixChoice
	for _, fix := range b.fixes {
		if !slices.Contains(fix.Blockers, string(kind)) || len(fix.Missing()) > 0 {
			continue
		}
		label := fix.Label
		if fix.Detail != "" {
			label += ": " + fix.Detail
		}
		choices = append(choices, fixChoice{key: fix.Key, label: label, run: func(m *gotermboard.Model) tea.Cmd {
			return b.runFix(m, fix, pr, kind, runs, worktree)
		}})
	}
	return choices
}

// mustProvider is the pull request's provider, which a listing read only from a known one.
func mustProvider(pr pullrequests.PullRequest) pullrequests.Provider {
	provider, _ := pullrequests.ProviderOf(pr.Provider)
	return provider
}

// runFix opens the fix's window behind the board, in the checkout, with the fields its command
// takes. A fix for failing checks gets their log, written to a file first, in {log}.
func (b *Board) runFix(m *gotermboard.Model, fix config.MergeFix, pr pullrequests.PullRequest, kind blocker, runs []string, worktree string) tea.Cmd {
	checkout, err := pullrequests.CheckoutOf(pr)
	if err != nil {
		m.Say(err.Error())
		return nil
	}
	fields := config.Fields{
		Number: pr.Number, Repo: pr.Repo, Slug: pr.Slug, Path: checkout, Worktree: worktree,
		Head: pr.Branch, Base: pr.Base, Blocker: string(kind),
	}
	name := config.Fill(fix.Window, fields)
	open := func(m *gotermboard.Model, fields config.Fields) tea.Cmd {
		if err := gotermboard.OpenWindowBehind(name, checkout, []string{config.FillCommand(fix.Command, fields)}, fix.Needs...); err != nil {
			m.Say(err.Error())
			return nil
		}
		b.windows.openedHere(name)
		m.Rebuild()
		m.Say(fmt.Sprintf("opened %s in a tmux window behind this one, and %s #%d reads %s while it is open", name, pr.Slug, pr.Number, fix.Reads()))
		return nil
	}
	provider := mustProvider(pr)
	if kind != failingChecksBlocker || len(runs) == 0 || provider.FailedLog == nil {
		return open(m, fields)
	}
	return b.start(work{
		pr:    pr,
		doing: fmt.Sprintf("reading the failing log of %s #%d for %s", pr.Slug, pr.Number, name),
		run: func(ctx context.Context) error {
			fields.Log, _, err = writeFailingLog(ctx, pr, provider, runs)
			return err
		},
		done: func(m *gotermboard.Model) tea.Cmd { return open(m, fields) },
	})
}

// hostVerb runs one of the host's fix commands on the pull request in the background, and reads
// the listings again once it has, because each moves the row's merge state or checks.
func (b *Board) hostVerb(pr pullrequests.PullRequest, argv []string, inCheckout bool, verb, doing, said string) tea.Cmd {
	return b.start(work{
		pr: pr, doing: doing, run: runClient(pr, verb, argv, inCheckout),
		done: func(m *gotermboard.Model) tea.Cmd {
			b.readAgain()
			m.Say(said)
			return nil
		},
	})
}

// rerunFailed runs each run's failed jobs again, one run at a time, and goes on past one that
// fails, so a failure costs only its own run and the footer names each that reran.
func (b *Board) rerunFailed(pr pullrequests.PullRequest, provider pullrequests.Provider, runs []string) tea.Cmd {
	var reran, failed []string
	reranAll := func() string {
		return fmt.Sprintf("reran the failed jobs of %s #%d, in run %s, so its checks run again", pr.Slug, pr.Number, strings.Join(reran, ", "))
	}
	return b.start(work{
		pr:    pr,
		doing: fmt.Sprintf("rerunning the failed jobs of %s #%d", pr.Slug, pr.Number),
		run: func(ctx context.Context) error {
			for _, run := range runs {
				argv, inCheckout := provider.Rerun(pr, run)
				if err := runClient(pr, "rerun run "+run+" of", argv, inCheckout)(ctx); err != nil {
					failed = append(failed, err.Error())
					continue
				}
				reran = append(reran, run)
			}
			if len(failed) > 0 {
				return errors.New(strings.Join(failed, "; "))
			}
			return nil
		},
		done: func(m *gotermboard.Model) tea.Cmd {
			b.readAgain()
			m.Say(reranAll())
			return nil
		},
		failed: func(m *gotermboard.Model, err error) tea.Cmd {
			if len(reran) == 0 {
				m.Say(err.Error())
				return nil
			}
			b.readAgain()
			m.Say(fmt.Sprintf("%s, and %v", reranAll(), err))
			return nil
		},
	})
}

// readFailingLog reads what each run's failed jobs logged and opens it full screen, kept in a
// file a merge fix can be handed too.
func (b *Board) readFailingLog(pr pullrequests.PullRequest, provider pullrequests.Provider, runs []string) tea.Cmd {
	var path, log string
	return b.start(work{
		pr:    pr,
		doing: fmt.Sprintf("reading the failing log of %s #%d", pr.Slug, pr.Number),
		run: func(ctx context.Context) error {
			var err error
			path, log, err = writeFailingLog(ctx, pr, provider, runs)
			return err
		},
		done: func(m *gotermboard.Model) tea.Cmd {
			if strings.TrimSpace(log) == "" {
				m.Say(fmt.Sprintf("run %s of %s #%d logged nothing for a failed job", strings.Join(runs, ", "), pr.Slug, pr.Number))
				return nil
			}
			m.Read(fmt.Sprintf("failing log of %s #%d, kept in %s", pr.Slug, pr.Number, homeAsTilde(path)), logDocument(log))
			return nil
		},
	})
}

// writeFailingLog is what each run's failed jobs logged, run by run, written to
// prs-failing-log-<provider>-<owner>.<name>-<n>-<random>.txt in the temporary directory, and
// that file's path. Two repositories can share a name, so the owner and provider name the file
// too. Neither host allows a dot in an owner, so the dot after it marks where the name starts.
// Nothing needs to find the file by its name, because its path is handed on. So it gets a new
// random name, created at 0600 only where nothing stood. A file or symlink that another
// local user plants in the shared directory is then never written through.
func writeFailingLog(ctx context.Context, pr pullrequests.PullRequest, provider pullrequests.Provider, runs []string) (string, string, error) {
	var log strings.Builder
	for _, run := range runs {
		argv, inCheckout := provider.FailedLog(pr, run)
		out, err := clientOutput(ctx, pr, "read run "+run+" of", argv, inCheckout)
		if err != nil {
			return "", "", err
		}
		log.Write(out)
	}
	owner, name, _ := strings.Cut(pullrequests.SlugKey(pr.Slug), "/")
	file, err := os.CreateTemp("", fmt.Sprintf("prs-failing-log-%s-%s.%s-%d-*.txt", pr.Provider, owner, name, pr.Number))
	if err != nil {
		return "", "", fmt.Errorf("could not keep the failing log of #%d: %w", pr.Number, err)
	}
	_, err = file.WriteString(log.String())
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(file.Name())
		return "", "", fmt.Errorf("could not keep the failing log of #%d: %w", pr.Number, err)
	}
	return file.Name(), log.String(), nil
}

// logDocument is a log as the Reader draws it, each line wrapped at the width, its colors and
// tabs taken out because the Reader lays out plain cells.
func logDocument(log string) gotermboard.Document {
	return func(width int) []gotermboard.Line {
		var lines []gotermboard.Line
		for line := range strings.Lines(log) {
			plain := strings.ReplaceAll(ansi.Strip(strings.TrimRight(line, "\r\n")), "\t", "  ")
			for wrapped := range strings.SplitSeq(ansi.Hardwrap(plain, max(width, 1), true), "\n") {
				lines = append(lines, gotermboard.Line{gotermboard.C(wrapped, "")})
			}
		}
		return lines
	}
}

// resolve merges origin/<base> into the pull request's head in the worktree, after fetching
// the base, and hands its conflicts to nvim's resolver there. A merge already under way there
// opens as it was left, and one committed asks to push. A head that already holds the base has
// nothing to merge, and says so.
func (b *Board) resolve(m *gotermboard.Model, pr pullrequests.PullRequest, w pullrequests.CatchUpWorktree) tea.Cmd {
	state := pullrequests.NoCatchUp
	var commits []string
	return b.start(work{
		pr:    pr,
		doing: fmt.Sprintf("merging origin/%s into %s #%d in %s", pr.Base, pr.Slug, pr.Number, homeAsTilde(w.Path)),
		run: func(ctx context.Context) error {
			if _, err := pullrequests.Fetch(ctx, w.Target); err != nil {
				return err
			}
			var err error
			if state, err = w.Start(ctx); err != nil || state != pullrequests.MergeUnpushed {
				return err
			}
			commits, err = w.Commits(ctx)
			return err
		},
		done: func(m *gotermboard.Model) tea.Cmd {
			switch state {
			case pullrequests.MergeStopped:
				return b.resolveInNvim(m, pr, w)
			case pullrequests.MergeUnpushed:
				b.askPush(m, pr, w, commits)
				return nil
			}
			m.Say(fmt.Sprintf("the head of %s #%d already holds origin/%s, so there was nothing to merge", pr.Slug, pr.Number, pr.Base))
			return nil
		},
	})
}

// resolveInNvim hands the terminal to nvim in the worktree, where Diffview with no revisions
// opens its three-way resolver on the merge's conflicts, and goes on from what nvim left once
// it exits.
func (b *Board) resolveInNvim(m *gotermboard.Model, pr pullrequests.PullRequest, w pullrequests.CatchUpWorktree) tea.Cmd {
	handedOver, err := handOverDiff(m, pullRequestDiff(pr, w.Path, ""), func(m *gotermboard.Model, ended gotermboard.NvimDiffEnding, err error, stderr []byte) tea.Cmd {
		switch {
		case ended.NoDiff != "":
			m.Say(fmt.Sprintf("%s; the merge waits in %s", ended.NoDiff, homeAsTilde(w.Path)))
			return nil
		case err != nil:
			m.Say(fmt.Sprintf("nvim ended resolving #%d: %s; the merge waits in %s", pr.Number, gotermboard.LastLine(stderr, err), homeAsTilde(w.Path)))
			return nil
		}
		return b.afterResolving(pr, w)
	})
	if err != nil {
		m.Say(fmt.Sprintf("nvim did not open to resolve #%d: %v; the merge waits in %s", pr.Number, err, homeAsTilde(w.Path)))
		return nil
	}
	return handedOver
}

// afterResolving reads what nvim left unmerged. With none left it commits the merge and asks
// to push it. With some left, or a merge git cannot commit, it offers the stop's choices.
func (b *Board) afterResolving(pr pullrequests.PullRequest, w pullrequests.CatchUpWorktree) tea.Cmd {
	var unmerged, commits []string
	state, stuck := pullrequests.MergeStopped, ""
	return b.start(work{
		pr:    pr,
		doing: fmt.Sprintf("committing the merge in %s", homeAsTilde(w.Path)),
		run: func(ctx context.Context) error {
			var err error
			if unmerged, err = w.Unmerged(ctx); err != nil || len(unmerged) > 0 {
				return err
			}
			switch state, err = w.Continue(ctx); {
			case err != nil && state == pullrequests.MergeStopped:
				stuck = err.Error()
				return nil
			case err != nil || state != pullrequests.MergeUnpushed:
				return err
			}
			commits, err = w.Commits(ctx)
			return err
		},
		done: func(m *gotermboard.Model) tea.Cmd {
			switch {
			case len(unmerged) > 0:
				listing := []gotermboard.Line{{gotermboard.C(fmt.Sprintf("%s still unmerged in %s:", counted(len(unmerged), "path"), homeAsTilde(w.Path)), gotermboard.Bold)}}
				for _, path := range unmerged {
					listing = append(listing, gotermboard.Line{gotermboard.C("    "+path, "")})
				}
				b.stoppedMenu(m, pr, w, listing)
			case stuck != "":
				b.stoppedMenu(m, pr, w, []gotermboard.Line{{gotermboard.C(stuck, gotermboard.Red)}})
			case state == pullrequests.MergeStopped:
				return b.resolveInNvim(m, pr, w)
			default:
				b.askPush(m, pr, w, commits)
			}
			return nil
		},
	})
}

// stoppedMenu offers what to do with a merge stopped with paths unmerged, or one git cannot
// commit: open nvim again, abort it, or hand it to a merge fix for conflicts.
func (b *Board) stoppedMenu(m *gotermboard.Model, pr pullrequests.PullRequest, w pullrequests.CatchUpWorktree, listing []gotermboard.Line) {
	choices := []fixChoice{
		{key: resolveKey, label: "resolve in nvim: open the merge again", run: func(m *gotermboard.Model) tea.Cmd { return b.resolveInNvim(m, pr, w) }},
		{key: abortKey, label: "abort the merge: git merge --abort, then remove the worktree", run: func(*gotermboard.Model) tea.Cmd { return b.abortCatchUp(pr, w) }},
	}
	choices = append(choices, b.configuredFixes(pr, conflictsBlocker, fixMenu{pr: pr}, w.Path)...)
	b.askFix(m, pr, listing, choices, fmt.Sprintf("left the merge stopped in %s; f, then n, opens it again", homeAsTilde(w.Path)))
}

// readPushable reads the commits a committed merge adds to the head branch, then asks to push
// them.
func (b *Board) readPushable(pr pullrequests.PullRequest, w pullrequests.CatchUpWorktree) tea.Cmd {
	var commits []string
	return b.start(work{
		pr:    pr,
		doing: fmt.Sprintf("reading the merge in %s", homeAsTilde(w.Path)),
		run: func(ctx context.Context) error {
			var err error
			commits, err = w.Commits(ctx)
			return err
		},
		done: func(m *gotermboard.Model) tea.Cmd {
			b.askPush(m, pr, w, commits)
			return nil
		},
	})
}

// maxListedCommits is the most commits the push question lists, so a long branch leaves the
// question on the screen.
const maxListedCommits = 10

// askPush lists the commits the push adds to the head branch and asks to push them. Enter
// alone pushes, because the person just resolved the merge, and origin takes the push only as
// a fast-forward, so it discards nobody's commits.
func (b *Board) askPush(m *gotermboard.Model, pr pullrequests.PullRequest, w pullrequests.CatchUpWorktree, commits []string) {
	listing := []gotermboard.Line{{gotermboard.C(fmt.Sprintf("%s to push to %s from %s:", counted(len(commits), "commit"), w.Branch, homeAsTilde(w.Path)), gotermboard.Bold)}}
	for i, commit := range commits {
		if i == maxListedCommits {
			listing = append(listing, gotermboard.Line{gotermboard.C(fmt.Sprintf("    and %d more", len(commits)-i), "")})
			break
		}
		listing = append(listing, gotermboard.Line{gotermboard.C("    "+commit, "")})
	}
	left := func() tea.Cmd {
		m.Say(fmt.Sprintf("left the merge unpushed in %s; f, then p, pushes it, and f, then a, removes it", homeAsTilde(w.Path)))
		return nil
	}
	m.Ask(gotermboard.Question{
		Listing: listing,
		Text:    fmt.Sprintf("push the merge to %s? [Y/n]", w.Branch),
		Typed:   true,
		Answer: func(typed string) tea.Cmd {
			if !slices.Contains([]string{"", "y", "yes"}, strings.ToLower(typed)) {
				return left()
			}
			return b.pushMerge(pr, w)
		},
		Cancel: left,
	})
}

// pushMerge pushes the merge to the head branch and removes the worktree, then reads the
// listings again for the merge state the push moves.
func (b *Board) pushMerge(pr pullrequests.PullRequest, w pullrequests.CatchUpWorktree) tea.Cmd {
	var pushed pullrequests.Pushed
	return b.start(work{
		pr:    pr,
		doing: fmt.Sprintf("pushing the merge of origin/%s into %s #%d to %s", pr.Base, pr.Slug, pr.Number, w.Branch),
		run: func(ctx context.Context) error {
			var err error
			pushed, err = w.Push(ctx)
			return err
		},
		done: func(m *gotermboard.Model) tea.Cmd {
			b.readAgain()
			said := fmt.Sprintf("pushed %s to %s, merging origin/%s into %s #%d", short(pushed.Commit), w.Branch, pr.Base, pr.Slug, pr.Number)
			if pushed.Unremove != "" {
				said += ". " + pushed.Unremove
			}
			m.Say(said)
			return nil
		},
		failed: func(m *gotermboard.Model, err error) tea.Cmd {
			m.Say(fmt.Sprintf("%v; the merge waits in %s: f, then p, pushes it again, and f, then a, removes it, so n merges into the newest head", err, homeAsTilde(w.Path)))
			return nil
		},
	})
}

// abortCatchUp abandons any merge under way in the worktree and removes it.
func (b *Board) abortCatchUp(pr pullrequests.PullRequest, w pullrequests.CatchUpWorktree) tea.Cmd {
	aborted := false
	return b.start(work{
		pr:    pr,
		doing: fmt.Sprintf("removing %s", homeAsTilde(w.Path)),
		run: func(ctx context.Context) error {
			var err error
			aborted, err = w.Abort(ctx)
			return err
		},
		done: func(m *gotermboard.Model) tea.Cmd {
			if aborted {
				m.Say(fmt.Sprintf("aborted the merge of origin/%s into %s #%d and removed %s", pr.Base, pr.Slug, pr.Number, homeAsTilde(w.Path)))
			} else {
				m.Say(fmt.Sprintf("removed %s, which held no merge under way", homeAsTilde(w.Path)))
			}
			return nil
		},
	})
}

// fixingCell is what the row reads while a merge fix's window is open on its pull request, and
// empty where none is. Only a row with a merge state can have opened one.
func (b *Board) fixingCell(pr pullrequests.PullRequest) gotermboard.Cell {
	if b.windows == nil || pr.MergeStateStatus == nil {
		return gotermboard.C("", "")
	}
	fields := config.Fields{Number: pr.Number, Repo: pr.Repo, Slug: pr.Slug}
	for _, fix := range b.fixes {
		if open, _ := b.windows.open(config.Fill(fix.Window, fields)); open {
			return gotermboard.C(fixGlyph+"  "+fix.Reads(), gotermboard.Yellow)
		}
	}
	return gotermboard.C("", "")
}
