package pullrequests

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Once a pull request merges, origin/<base> holds its head, so three-dot from origin/<base> is
// empty. Three-dot from the base before the merge holds the branch's change and nothing that
// landed on the base meanwhile. Before the merge there is no such base.
func TestAMergedPullRequestDiffsFromItsBaseBeforeTheMerge(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(file string) {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(file), 0o644); err != nil {
			t.Fatal(err)
		}
		git("add", file)
		git("commit", "-q", "-m", file)
	}
	git("init", "-q", "-b", "main")
	commit("base.txt")
	git("switch", "-q", "-c", "feature")
	commit("feature.txt")
	git("switch", "-q", "main")
	commit("meanwhile.txt")
	target := LocalDiff{Number: 7, Repo: "acme/widget", Checkout: dir, Base: "main"}
	git("update-ref", target.Ref(), "feature")
	git("update-ref", "refs/remotes/origin/main", "main")
	if before, err := BaseBeforeMerge(t.Context(), target); err != nil || before != "" {
		t.Fatalf("an unmerged pull request has no base before a merge, got %q, %v", before, err)
	}
	if held, err := BaseHolds(t.Context(), target); err != nil || held {
		t.Fatalf("origin/main holds no head it has not merged, as after a squash, got %v, %v", held, err)
	}

	git("merge", "-q", "--no-ff", "feature", "-m", "merge feature")
	commit("after.txt")
	git("update-ref", "refs/remotes/origin/main", "main")
	before, err := BaseBeforeMerge(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	if empty := git("diff", "--name-only", target.Range()); empty != "" {
		t.Fatalf("three-dot from origin/main should be empty once merged, got %q", empty)
	}
	if got := git("diff", "--name-only", before+"..."+target.Ref()); got != "feature.txt" {
		t.Errorf("the merged pull request diffs %q, want only feature.txt", got)
	}
	if held, err := BaseHolds(t.Context(), target); err != nil || !held {
		t.Errorf("origin/main holds the head it merged, got %v, %v", held, err)
	}
}
