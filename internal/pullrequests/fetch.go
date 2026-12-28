package pullrequests

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// checkoutLockPoll is how often a fetch waiting on another's lock tries it again. A flock that
// blocks cannot hear a canceled context.
const checkoutLockPoll = 100 * time.Millisecond

// lockCheckout waits until no other prs, in this process or another, holds the checkout's
// lock, then holds it until release. git fetches into one checkout one at a time, because two
// at once contend for its ref locks and one of them fails, and a board and a prs tui --pr can
// both fetch into one checkout. The lock is a flock on prs.lock in the repository's common git
// directory, so every worktree of one repository shares it. The kernel frees it when its
// holder exits, however it exits. The file is never removed, because a process that removed it
// would lock a new file while another still held the old one.
func lockCheckout(ctx context.Context, checkout string) (release func(), err error) {
	out, err := Run(ctx, checkout, "git", "rev-parse", "--git-common-dir")
	if err != nil {
		return nil, fmt.Errorf("git could not find the repository of %s: %w", checkout, err)
	}
	dir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(checkout, dir)
	}
	path := filepath.Join(dir, "prs.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("could not open the checkout's lock: %w", err)
	}
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = file.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = file.Close()
			return nil, fmt.Errorf("could not take the lock %s: %w", path, err)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, fmt.Errorf("another prs held the lock %s: %w", path, ctx.Err())
		case <-time.After(checkoutLockPoll):
		}
	}
}

// CheckoutOf is the pull request's checkout on this disk, which d, a window action and bbkt
// each run in.
func CheckoutOf(pr PullRequest) (string, error) {
	if pr.Path == "" {
		return "", fmt.Errorf("%s is not checked out on this machine", pr.Repo)
	}
	if info, err := os.Stat(pr.Path); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%s is registered at %s, which does not exist", pr.Repo, pr.Path)
	}
	return pr.Path, nil
}

// LocalDiff is a pull request as git diffs it in its checkout here: its head fetched into a
// ref of its own, diffed three-dot from origin/<base>, from where the branch left its base,
// which is what the provider shows. d opens it, and the Diff section reads it where the
// host's client has no diff.
type LocalDiff struct {
	Number int
	// Repo is the bare name, a label. Provider and Slug identify the repository.
	Repo     string
	Provider string
	Slug     string
	Checkout string
	// Head is the pull request's head on origin, as its provider names it.
	Head string
	// Base is the branch the listing says it targets, or origin's default where it names none.
	Base string
}

// LocalDiffOf is the pull request's LocalDiff, or why it has none. The base is the one the
// listing reports, because a pull request stacked on another targets its parent, and a diff
// against main would show both as one change.
func LocalDiffOf(ctx context.Context, pr PullRequest) (LocalDiff, error) {
	provider, err := ProviderOf(pr.Provider)
	if err != nil {
		return LocalDiff{}, err
	}
	checkout, err := CheckoutOf(pr)
	if err != nil {
		return LocalDiff{}, err
	}
	target := LocalDiff{Number: pr.Number, Repo: pr.Repo, Provider: pr.Provider, Slug: pr.Slug, Checkout: checkout, Head: provider.Head(pr), Base: pr.Base}
	if target.Base == "" {
		target.Base = defaultBranch(ctx, checkout)
	}
	switch {
	case target.Base == "":
		return LocalDiff{}, fmt.Errorf("could not work out what #%d is based on", pr.Number)
	case target.Head == "":
		return LocalDiff{}, fmt.Errorf("#%d in %s names no source branch to fetch", pr.Number, pr.Repo)
	}
	return target, nil
}

// Ref is where the head is fetched to. It sits under refs/remotes/origin, so it never shows
// as a branch.
func (t LocalDiff) Ref() string { return "refs/remotes/origin/pr/" + strconv.Itoa(t.Number) }

// Range is what git diffs: three-dot, from where the branch left origin/<base>.
func (t LocalDiff) Range() string { return "origin/" + t.Base + "..." + t.Ref() }

// RangeFrom is what git diffs from commit, which the head holds, to the head: what was pushed
// after it.
func (t LocalDiff) RangeFrom(commit string) string { return commit + ".." + t.Ref() }

// HeadHolds says the head fetched into the target's Ref has commit in its history, and fails
// where git could not answer. A commit git does not have here is in no history the fetch
// brought. git says each answer by its exit status, 1 for no, so a failure never reads as no.
func HeadHolds(ctx context.Context, t LocalDiff, commit string) (bool, error) {
	_, said, err := run(ctx, t.Checkout, "git", "rev-parse", "--verify", "--quiet", commit+"^{commit}")
	switch {
	case exitedWith(err, 1):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("git could not say whether %s has %s: %s", t.Repo, commit, orError(said, err))
	}
	_, said, err = run(ctx, t.Checkout, "git", "merge-base", "--is-ancestor", commit, t.Ref())
	switch {
	case err == nil:
		return true, nil
	case exitedWith(err, 1):
		return false, nil
	}
	return false, fmt.Errorf("git could not say whether #%d's head holds %s: %s", t.Number, commit, orError(said, err))
}

// BaseMergedSince says the branch took in commits from origin/<base> after commit, as a merge
// of its base into it or GitHub's update of the branch does. A diff from commit to the head
// would then show the base's changes as the branch's own. Where the head holds commit, the
// two meet origin/<base> at the same commit unless such a merge came between them.
func BaseMergedSince(ctx context.Context, t LocalDiff, commit string) (bool, error) {
	var met [2]string
	for i, revision := range []string{commit, t.Ref()} {
		out, said, err := run(ctx, t.Checkout, "git", "merge-base", revision, "origin/"+t.Base)
		if err != nil {
			return false, fmt.Errorf("git could not find where %s meets origin/%s: %s", revision, t.Base, orError(said, err))
		}
		met[i] = strings.TrimSpace(string(out))
	}
	return met[0] != met[1], nil
}

// BaseBeforeMerge is origin/<base> as it stood just before the merge that took the head in, and
// empty where origin/<base> holds no merge of the head. Once a pull request merges, origin/<base>
// holds its head, so a diff three-dot from origin/<base> is empty. Three-dot from this commit
// diffs what the branch brought, as the provider shows a merged pull request. The merge is the
// oldest commit on origin/<base>'s first-parent line that descends from the head.
func BaseBeforeMerge(ctx context.Context, t LocalDiff) (string, error) {
	out, said, err := run(ctx, t.Checkout, "git", "rev-list", "--ancestry-path", "--first-parent", "--reverse", t.Ref()+"..origin/"+t.Base)
	if err != nil {
		return "", fmt.Errorf("git could not find where origin/%s took in #%d: %s", t.Base, t.Number, orError(said, err))
	}
	merge, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	if merge == "" {
		return "", nil
	}
	parents, said, err := run(ctx, t.Checkout, "git", "rev-list", "--parents", "-n", "1", merge)
	if err != nil {
		return "", fmt.Errorf("git could not read %s's parents: %s", merge, orError(said, err))
	}
	fields := strings.Fields(string(parents))
	if len(fields) < 3 {
		return "", nil
	}
	return fields[1], nil
}

// BaseHolds says origin/<base> has the head in its history, as after a fast-forward merge, and
// fails where git could not answer. A squash merge leaves the head out of origin/<base>.
func BaseHolds(ctx context.Context, t LocalDiff) (bool, error) {
	_, said, err := run(ctx, t.Checkout, "git", "merge-base", "--is-ancestor", t.Ref(), "origin/"+t.Base)
	switch {
	case err == nil:
		return true, nil
	case exitedWith(err, 1):
		return false, nil
	}
	return false, fmt.Errorf("git could not say whether origin/%s holds #%d's head: %s", t.Base, t.Number, orError(said, err))
}

// exitedWith says err is a client that ran and exited with status.
func exitedWith(err error, status int) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == status
}

// orError is what a client said on stderr, or its error where it said nothing.
func orError(said string, err error) string {
	if said != "" {
		return said
	}
	return err.Error()
}

// defaultBranch is the branch origin's HEAD names, for a provider whose listing reports no
// base.
func defaultBranch(ctx context.Context, checkout string) string {
	out, err := Run(ctx, checkout, "git", "symbolic-ref", "--short", "refs/remotes/origin/HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.TrimSpace(string(out)), "origin/")
}

// Fetched is what a fetch left in the checkout.
type Fetched struct {
	// Head is the commit the target's Ref holds.
	Head string
	// BaseFault is why fetching the base failed. A diff then runs against the origin/<base>
	// an earlier fetch left.
	BaseFault string
}

// Fetch is d's fetch, which the person asked for: the target's head into its Ref, then its
// base, as their own git fetch would move origin/<base>. It never checks the branch out,
// which would abort on uncommitted work and disturb the tree where there is none.
func Fetch(ctx context.Context, t LocalDiff) (Fetched, error) { return fetch(ctx, t, true) }

// FetchHead is the Diff section's fetch, which nobody asked for: the target's head into its
// Ref and nothing more. It writes no FETCH_HEAD and starts no maintenance, so every ref and
// file another program reads stays as it was, and the diff runs against the origin/<base>
// already there.
func FetchHead(ctx context.Context, t LocalDiff) (Fetched, error) { return fetch(ctx, t, false) }

func fetch(ctx context.Context, t LocalDiff, withBase bool) (Fetched, error) {
	release, err := lockCheckout(ctx, t.Checkout)
	if err != nil {
		return Fetched{}, fmt.Errorf("could not fetch #%d in %s: %w", t.Number, t.Repo, err)
	}
	defer release()
	if _, err := Run(ctx, t.Checkout, headFetch(withBase, t)...); err != nil {
		return Fetched{}, fmt.Errorf("could not fetch #%d in %s: %w", t.Number, t.Repo, err)
	}
	baseFault := ""
	if withBase {
		// The base is spelled as its whole ref, so a branch named like an option reaches git as
		// a name. git still moves origin/<base>, because the ref matches origin's refs/heads/*.
		if _, err := Run(ctx, t.Checkout, "git", "fetch", "--quiet", "origin", "refs/heads/"+t.Base); err != nil {
			baseFault = err.Error()
		}
	}
	return fetchedInto(ctx, t, withBase, baseFault)
}

// fetchHeads fetches the head of each of targets, which share one checkout, into its Ref as
// FetchHead does, in one git fetch. Most of a fetch's time is reaching origin, so the heads
// cost about what one does. git fetches none of them where origin lacks one.
func fetchHeads(ctx context.Context, targets []LocalDiff) error {
	checkout := targets[0].Checkout
	release, err := lockCheckout(ctx, checkout)
	if err != nil {
		return err
	}
	defer release()
	_, err = Run(ctx, checkout, headFetch(false, targets...)...)
	return err
}

// headFetch is the git fetch of each target's head into its Ref. One nobody asked for writes
// no FETCH_HEAD and starts no maintenance.
func headFetch(asked bool, targets ...LocalDiff) []string {
	argv := []string{"git", "fetch", "--quiet", "--force"}
	if !asked {
		argv = append(argv, "--no-write-fetch-head", "--no-auto-maintenance")
	}
	argv = append(argv, "origin")
	for _, t := range targets {
		argv = append(argv, t.Head+":"+t.Ref())
	}
	return argv
}

// fetchedInto reads what a fetch left in the target's Ref, and fails where the checkout has no
// origin/<base> to diff it against.
func fetchedInto(ctx context.Context, t LocalDiff, withBase bool, baseFault string) (Fetched, error) {
	got := Fetched{BaseFault: baseFault}
	if _, err := Run(ctx, t.Checkout, "git", "rev-parse", "--verify", "--quiet", "origin/"+t.Base); err != nil {
		switch {
		case !withBase:
			return Fetched{}, fmt.Errorf("%s has no origin/%s to diff against, which d fetches", t.Repo, t.Base)
		case got.BaseFault != "":
			return Fetched{}, fmt.Errorf("%s has no origin/%s to diff against: %s", t.Repo, t.Base, got.BaseFault)
		}
		return Fetched{}, fmt.Errorf("%s has no origin/%s to diff against", t.Repo, t.Base)
	}
	out, err := Run(ctx, t.Checkout, "git", "rev-parse", "--verify", t.Ref())
	if err != nil {
		return Fetched{}, fmt.Errorf("could not read the head fetched for #%d: %w", t.Number, err)
	}
	got.Head = strings.TrimSpace(string(out))
	return got, nil
}
