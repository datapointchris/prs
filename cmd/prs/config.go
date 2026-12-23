package main

import (
	"fmt"
	"strings"

	"github.com/datapointchris/goclikit"
	"github.com/spf13/cobra"

	"github.com/datapointchris/prs/internal/config"
	"github.com/datapointchris/prs/internal/pullrequests"
)

func configCommand() *cobra.Command {
	cmd := goclikit.AsNamespace(&cobra.Command{
		Use:   "config",
		Short: "Show where prs's config lives and what it says",
		Example: `  # which repos prs reads, how often it refreshes, and where each value came from
  prs config show
  # open the config file in your editor
  $EDITOR "$(prs config path)"`,
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "path",
		Short: "Print the config file's path",
		Long: fmt.Sprintf(`Print the config file's path, $XDG_CONFIG_HOME/prs/config.yml, whether or not it
exists. The file is YAML:

  repos_registry: ~/repos.json
  refresh_every_seconds: %[1]d
  closed_refresh_every_seconds: %[2]d
  diff_section_max_lines: %[4]d
  window_actions:
    - key: r
      label: claude review
      detail: a Claude window reviewing it
      needs: [claude]
      providers: [github]
      window: "review {repo} #{number}"
      command: claude '/review-pr {number}'
      runs_review_round: true
  recaps:
    needs: [recap]
    list: [recap, list]
    show: [recap, show, "--{kind}", "{label}"]
    write: [recap, write, "--{kind}", "{label}"]
  worktree_root: ~/.worktrees
  merge_fixes:
    - key: c
      label: hand to claude
      needs: [claude]
      blockers: [conflicts, behind, failing-checks]
      window: "fix {repo} #{number}"
      command: claude '/make-mergeable {number} {blocker}'
      row_reads: claude fixing

repos_registry names the repo registry, a JSON file of repos:

  {"repos": [
    {"name": "widget", "owner": "acme", "path": "~/code/widget", "status": "active"}
  ]}

owner is the GitHub owner or the Bitbucket project key. prs reads only the repos whose
status is active. path is where the repo is checked out, and may be left out. provider
names the host of a repo that is not on GitHub. PRS_REPOS_REGISTRY names the registry
ahead of the config file, and with neither prs reads $XDG_DATA_HOME/prs/repos.json. In
place of a registry, owners lists GitHub users and organizations whose every repo is read:

  owners: [acme, octo]

With no registry anywhere and no owners, prs reads the repos your GitHub login owns.

refresh_every_seconds is how often prs tui reads each provider's open pull requests again
while it is open, a whole number of seconds, 1 or more, and %[1]d where the file does not
say. closed_refresh_every_seconds is the same for the recently closed and for what changed in
the Summary tab's history, and %[2]d where the file does not say. Each GitHub read spends points from the token's hourly GraphQL
allowance, about a point for every %[3]d repos whichever it reads, so a shorter interval spends
them faster. gh api rate_limit shows what is left.

diff_section_max_lines is the most lines a pull request may add and remove for the Diff
section of its document to show the diff whole, a whole number, 1 or more, and %[4]d where
the file does not say. A larger one's section names how many lines it changes and the key
that opens it.

Each window action is a key that runs its command in a new tmux window in the pull
request's checkout. needs are the programs it runs, and a machine missing one is not
offered the key. {number}, {repo} and {slug} are filled in. Quote a value holding " #",
which YAML otherwise reads as a comment. runs_review_round marks a command that runs a
Claude review round, so the row reads claude running while its window is open, until a
round finishes after the key opened it.

recaps names the three commands prs tui's recaps tab runs, each an argv run with no shell,
so one that pipes runs through sh -c. list prints the windows a recap is written for, in
the order the tab draws them, one a line as its kind and its label, such as day 2026-11-06,
and prs reads nothing else it prints. show prints one window's recap as markdown. write
writes one, a model call, and may be left out. %[5]s in show and
write are filled in from the window. needs are the programs the commands run beyond each
one's first, and a machine missing one draws no recaps tab, as a config naming no list does.

f, or m on a pull request GitHub will not merge, opens a menu of fixes for what blocks it.
Resolving a conflict merges the pull request's base into its head in a worktree of the
checkout, detached at the head, under worktree_root, in <provider>/<owner>/<name> under
it, and $XDG_DATA_HOME/prs/worktrees where the file does not say.

Each merge fix adds a choice to that menu for the kinds of blocker it names in blockers:

  %[6]s

Its command runs in a tmux window opened behind the board, in the checkout, and the row
reads row_reads, or fixing, while the window is open. window takes the window action's
placeholders, so the board finds the window from the row. command takes these:

  %[7]s

{path} is the checkout, {worktree} the worktree where a merge waits in one, {head} and
{base} the branches, {blocker} the kind, and {log} a file holding the failing checks' log.
Each is empty where it does not apply. A branch name can hold ; or $, so prs quotes these
for the shell itself, and a command that puts one inside quotes of its own is refused:

  %[8]s`, int(config.DefaultRefreshEvery.Seconds()), int(config.DefaultClosedRefreshEvery.Seconds()),
			pullrequests.ReposPerSearch, config.DefaultDiffSectionMaxLines, strings.Join(config.RecapPlaceholders(), " and "),
			strings.Join(config.BlockerKinds, ", "), strings.Join(config.FixPlaceholders(), ", "),
			strings.Join(config.ShellQuotedPlaceholders(), ", ")),
		Example: `  # where prs reads its config from, whether or not the file exists
  prs config path
  # open it in your editor
  $EDITOR "$(prs config path)"`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := config.Path()
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), path)
			return err
		},
	})
	cmd.AddCommand(configShowCommand())
	return cmd
}

// shellWords is argv as a shell reads it back, each argument quoted by config.ShellWord. An
// argument that is safe once its recap placeholders are set aside shows bare, so the line
// reads as the config wrote it.
func shellWords(argv []string) string {
	var pairs []string
	for _, name := range config.RecapPlaceholders() {
		pairs = append(pairs, name, "x")
	}
	withoutPlaceholders := strings.NewReplacer(pairs...)
	words := make([]string, len(argv))
	for i, arg := range argv {
		if safe := withoutPlaceholders.Replace(arg); safe != "" && config.ShellWord(safe) == safe {
			words[i] = arg
			continue
		}
		words[i] = config.ShellWord(arg)
	}
	return strings.Join(words, " ")
}
