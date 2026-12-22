package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/datapointchris/gotermboard"
	"github.com/datapointchris/gotermboard/floortest"
	"github.com/datapointchris/gotermstyle"
	"github.com/datapointchris/tuidrive"
	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/datapointchris/prs/internal/board"
	"github.com/datapointchris/prs/internal/pullrequests"
)

// standInToken is the token the stand-in GitHub takes, so a request carrying none is refused
// as GitHub refuses it.
const standInToken = "stand-in-token"

// standIn is prs run against a stand-in GitHub answering the listing with
// testdata/search.json, the closed listing with testdata/search-closed.json, and one pull
// request with testdata/pull-request-<number>.json where there is one, else the listing's
// row over testdata/pull-request.json, a stand-in
// bbkt answering testdata/bbkt-list.json, and a stand-in gh, tmux, claude, git, nvim and
// editor. Each records its arguments, and a client records the body it was handed to post,
// so no test reads a real account, changes a real pull request or starts a real Claude.
//
// The stand-in gh holds no login, takes a second to merge, so the work shows under way, and
// refuses to merge #13 in gh's own words. The stand-in git names fetchedHead as any ref's
// commit, and diffs a pull request's fetched head as testdata/pull-request-<number>.diff,
// which the stand-in GitHub sends as its diff too. The stand-in tmux names prs's window prs,
// and lists each window it opened, which the windows file holds one to a line.
// The stand-in nvim also records the variables naming the pull request's files, appends each
// script it sources to handed.vim, and copies each file to handed.md and handed.threads.json,
// since prs removes them once nvim exits.
// The stand-in gh updates a branch, readies a draft and reruns a run, and logs one failed
// test for any run. The stand-in git finds two files conflicting with any base, keeps the
// worktrees it adds, and stops a merge, unmerged where the unmerged file says.
type standIn struct {
	env      map[string]string
	config   string
	checkout string
	ledger   string
	tmp      string
	recorded string
	handed   string
	windows  string
	// worktrees is the config's worktree_root, and unmerged the file whose lines the stand-in
	// git names as unmerged in a merge under way.
	worktrees string
	unmerged  string
	github    *gitHub
}

// fetchedHead is the commit the stand-in git names for any ref.
const fetchedHead = "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b"

// rebasedAway is a commit the stand-in git does not have, as one a rebase took off a branch
// is missing from a checkout that fetched the branch after it. Every other commit is in the
// history of every head.
const rebasedAway = "5ca1ab1e5ca1ab1e5ca1ab1e5ca1ab1e5ca1ab1e"

// gitHub is the stand-in GitHub's listing, which a test changes while prs runs. It answers
// testdata/search.json until a test hands it another listing, and refuses each listing with
// a 502 while down. One pull request reads as the listing's row over testdata/pull-request.json,
// with the merge state mergeStates names for its number where it names one, and each such read
// is recorded beside the stand-in programs' arguments. Once a test calls withRounds, it also
// carries a review round.
type gitHub struct {
	mu          sync.Mutex
	listing     []byte
	down        bool
	mergeStates map[int]string
	failedRuns  map[int]string
	recorded    string
	rounds      bool
	pushed      bool
	// history is the merged and closed pull requests the history search finds, and
	// historyQueries each query it was asked, in order.
	history        []map[string]any
	historyQueries []string
}

// readsAs has one pull request read on its own carry state as its merge state, and the
// mergeable GitHub pairs with it, whatever the listing says.
func (g *gitHub) readsAs(number int, state string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mergeStates[number] = state
}

// failsIn has one pull request read on its own carry its test check failed, in the GitHub
// Actions run named run.
func (g *gitHub) failsIn(number int, run string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.failedRuns[number] = run
}

// withRounds has each pull request read on its own carry the review round in
// testdata/review-round.json, a real one, cut per pull request as withRoundOf says.
func (g *gitHub) withRounds() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rounds = true
}

// serveOne answers a read of one pull request: the listing's row for number laid over
// testdata/pull-request.json, which carries the detail.
func (g *gitHub) serveOne(w http.ResponseWriter, number int) {
	g.mu.Lock()
	listing, state, failedRun, rounds, pushed := g.listing, g.mergeStates[number], g.failedRuns[number], g.rounds, g.pushed
	g.mu.Unlock()
	if listing == nil {
		listing, _ = os.ReadFile(filepath.Join("testdata", "search.json"))
	}
	raw, _ := os.ReadFile(filepath.Join("testdata", "pull-request.json"))
	var answer, rows map[string]any
	_ = json.Unmarshal(raw, &answer)
	_ = json.Unmarshal(listing, &rows)
	pr := answer["data"].(map[string]any)["repository"].(map[string]any)["pullRequest"].(map[string]any)
	for _, node := range rows["data"].(map[string]any)["s0"].(map[string]any)["nodes"].([]any) {
		if row := node.(map[string]any); row["number"] == float64(number) {
			maps.Copy(pr, row)
		}
	}
	if state != "" {
		pr["mergeStateStatus"], pr["mergeable"] = state, map[string]string{"DIRTY": "CONFLICTING", "UNKNOWN": "UNKNOWN"}[state]
		if pr["mergeable"] == "" {
			pr["mergeable"] = "MERGEABLE"
		}
	}
	if failedRun != "" {
		rollup := pr["head"].(map[string]any)["nodes"].([]any)[0].(map[string]any)["commit"].(map[string]any)["statusCheckRollup"].(map[string]any)
		rollup["contexts"].(map[string]any)["nodes"].([]any)[0] = map[string]any{
			"__typename": "CheckRun", "name": "test", "status": "COMPLETED", "conclusion": "FAILURE",
			"detailsUrl": "https://github.com/acme/widget/actions/runs/" + failedRun + "/job/7",
		}
	}
	if rounds {
		if err := withRoundOf(pr, number); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	if pushed {
		withPushesOf(pr, number)
	}
	file, err := os.OpenFile(g.recorded, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		_, _ = fmt.Fprintf(file, "github\npullRequest\n%d\n", number)
		_ = file.Close()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(answer)
}

// withRoundOf adds to pr's reviews and comments the cut of testdata/review-round.json its
// number takes.
func withRoundOf(pr map[string]any, number int) error {
	var round struct {
		Reviews struct {
			Nodes []map[string]any `json:"nodes"`
		} `json:"submittedReviews"`
		Comments struct {
			Nodes []map[string]any `json:"nodes"`
		} `json:"comments"`
	}
	held, err := os.ReadFile(filepath.Join("testdata", "review-round.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(held, &round); err != nil {
		return err
	}
	reviews, comments := round.Reviews.Nodes, round.Comments.Nodes
	g1 := reviews[slices.IndexFunc(reviews, func(review map[string]any) bool { return strings.Contains(fmt.Sprint(review["body"]), " reviewer=G1 ") })]
	// One finished round, one cut short, one under a version prs does not read.
	switch number {
	case 13:
		// A finding quoting <details>, as one on a reader of this grammar would, keeps its
		// review read. Anyone who can comment can post a round's marker, and an outsider's
		// round 99 counts in no round.
		g1["body"] = strings.ReplaceAll(fmt.Sprint(g1["body"]), "with a hidden ssh prompt", "with a hidden ssh prompt, which no `<details>` block shows")
		comments = append(comments, map[string]any{
			"author": map[string]any{"login": "mallory", "__typename": "User"}, "authorAssociation": "NONE",
			"body": "<!-- pr-review-round v6 round=99 head=abc1234 -->\n## Review round 99\n\nNothing to fix.\n\n" +
				"<details><summary>Round record</summary>\n\n````json\n" + `{"round": 99, "reviewers": [{"label": "G1", "status": "ran", "findings": 0}]}` + "\n````\n\n</details>\n",
			"createdAt": time.Now().Add(-time.Minute).Format(time.RFC3339), "url": "https://github.com/acme/widget/pull/13#issuecomment-99",
		})
	case 5:
		reviews, comments = reviews[:3], nil
		for _, review := range reviews {
			review["submittedAt"] = time.Now().Add(-2 * time.Hour).Format(time.RFC3339)
		}
	case 12:
		g1["body"] = strings.Replace(fmt.Sprint(g1["body"]), "<!-- pr-review v6 ", "<!-- pr-review v7 ", 1)
		reviews, comments = []map[string]any{g1}, nil
	default:
		return nil
	}
	for key, added := range map[string][]map[string]any{"submittedReviews": reviews, "comments": comments} {
		connection := pr[key].(map[string]any)
		nodes := connection["nodes"].([]any)
		for _, node := range added {
			nodes = append(nodes, node)
		}
		connection["nodes"], connection["totalCount"] = nodes, len(nodes)
	}
	return nil
}

// withPushes has each pull request read on its own stand as withPushesOf says against its
// newest review.
func (g *gitHub) withPushes() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pushed = true
}

// withPushesOf has widget #12's head two commits past mona's review, with a thread on a
// line its base removed, gadget #5 reviewed by nobody, and widget #13's review read at
// rebasedAway, which no commit on its branch is.
func withPushesOf(pr map[string]any, number int) {
	reviews := pr["submittedReviews"].(map[string]any)
	switch number {
	case 12:
		history := pr["history"].(map[string]any)
		nodes := history["nodes"].([]any)
		pushed := map[string]any{"commit": map[string]any{
			"oid": "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00", "messageHeadline": "fix: drop the expired entries",
			"committedDate": "2026-11-02T11:00:00Z", "author": map[string]any{"name": "Octo Cat", "user": nil},
		}}
		history["nodes"], history["totalCount"] = []any{nodes[0], pushed, nodes[1]}, 3
		threads := pr["reviewThreads"].(map[string]any)
		removed := map[string]any{
			"path": "cache/cache.go", "line": 3, "diffSide": "LEFT", "isResolved": false, "isOutdated": false,
			"comments": map[string]any{"totalCount": 0, "nodes": []any{}},
		}
		threads["nodes"] = append(threads["nodes"].([]any), removed)
		threads["totalCount"] = len(threads["nodes"].([]any))
	case 5:
		reviews["nodes"], reviews["totalCount"] = []any{}, 0
	case 13:
		reviews["nodes"].([]any)[0].(map[string]any)["commit"] = map[string]any{"oid": rebasedAway}
	}
}

func (g *gitHub) answer(listing []byte) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.listing, g.down = listing, false
}

func (g *gitHub) fail() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.down = true
}

// serveListing answers a listing request as the test last said. A search for closed pull
// requests reads testdata/search-closed.json, keeping those updated at or after the instant
// its updated:>= qualifier names, as GitHub does, so a query without one finds none.
func (g *gitHub) serveListing(w http.ResponseWriter, r *http.Request, query string) {
	g.mu.Lock()
	listing, down := g.listing, g.down
	g.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case down:
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"message": "Server Error"}`))
	case strings.Contains(query, "is:closed"):
		_, _ = w.Write(closedSince(query))
	case listing == nil:
		http.ServeFile(w, r, filepath.Join("testdata", "search.json"))
	default:
		_, _ = w.Write(listing)
	}
}

// closedSince is testdata/search-closed.json holding only the pull requests updated at or
// after the updated:>= instant in query.
func closedSince(query string) []byte {
	var since time.Time
	if at := regexp.MustCompile(`updated:>=(\S+)`).FindStringSubmatch(query); at != nil {
		since, _ = time.Parse(time.RFC3339, at[1])
	}
	raw, _ := os.ReadFile(filepath.Join("testdata", "search-closed.json"))
	var doc struct {
		Data map[string]struct {
			Nodes []map[string]any `json:"nodes"`
		} `json:"data"`
	}
	_ = json.Unmarshal(raw, &doc)
	var nodes []map[string]any
	for _, node := range doc.Data["s0"].Nodes {
		updated, _ := time.Parse(time.RFC3339, fmt.Sprint(node["updatedAt"]))
		if !since.IsZero() && !updated.Before(since) {
			nodes = append(nodes, node)
		}
	}
	answer, _ := json.Marshal(map[string]any{"data": map[string]any{"s0": map[string]any{"issueCount": len(nodes), "nodes": nodes}}})
	return answer
}

// gitHubStandIn serves GitHub's GraphQL endpoint on a unix socket and returns a gh config
// directory whose http_unix_socket names it, which go-gh then sends every request through.
// The socket sits under a short temporary directory, because a socket's path has a length
// limit that a test's own temporary directory can pass.
func gitHubStandIn(t *testing.T, listing *gitHub) string {
	ctx := t.Context()
	t.Helper()
	dir, err := os.MkdirTemp("", "prs-gh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "gh.sock")
	listener, err := (&net.ListenConfig{}).Listen(ctx, "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "token "+standInToken {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"message": "Bad credentials"}`))
			return
		}
		// REST sends a pull request's diff only under the diff media type.
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/pulls/") {
			if r.Header.Get("Accept") != "application/vnd.github.diff" {
				http.Error(w, "asked for no diff", http.StatusUnsupportedMediaType)
				return
			}
			http.ServeFile(w, r, filepath.Join("testdata", "pull-request-"+path.Base(r.URL.Path)+".diff"))
			return
		}
		var request struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.Contains(request.Query, "fragment HistoryRow") {
			listing.serveHistory(w, request.Variables)
			return
		}
		if !strings.Contains(request.Query, "pullRequest(number:") {
			listing.serveListing(w, r, fmt.Sprint(request.Variables["s0"]))
			return
		}
		// A pull request outside the listing has a file of its own.
		if own := fmt.Sprintf("pull-request-%v.json", request.Variables["number"]); fileExists(filepath.Join("testdata", own)) {
			w.Header().Set("Content-Type", "application/json")
			http.ServeFile(w, r, filepath.Join("testdata", own))
			return
		}
		number, _ := request.Variables["number"].(float64)
		listing.serveOne(w, int(number))
	}))
	server.Listener = listener
	server.Start()
	t.Cleanup(server.Close)
	config := filepath.Join(dir, "gh")
	if err := os.MkdirAll(config, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(config, "config.yml"), []byte("http_unix_socket: "+socket+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return config
}

// underRow matches a row whose first line holds title and whose second holds below.
func underRow(title, below string) string {
	return regexp.QuoteMeta(title) + `[^\n]*\n[^\n]*` + regexp.QuoteMeta(below)
}

// headed matches a group's header: the title, then how many rows it counts. gotermboard draws
// what sits between them, so any space or punctuation on the one line does.
func headed(title string, count int) string {
	return regexp.QuoteMeta(title) + `[^\w\n]+` + strconv.Itoa(count) + `\b`
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func removeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func newStandIn(t *testing.T) standIn {
	t.Helper()
	dir := t.TempDir()
	listed, err := filepath.Abs(filepath.Join("testdata", "bbkt-list.json"))
	if err != nil {
		t.Fatal(err)
	}
	// TMPDIR is short, since nvim's socket sits in it and t.TempDir's test-named directory can
	// leave a socket's path longer than a unix socket takes.
	tmp, err := os.MkdirTemp("", "prs-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	s := standIn{
		config: filepath.Join(dir, "config", "prs", "config.yml"), checkout: filepath.Join(dir, "widget"), ledger: filepath.Join(dir, "ledger"),
		tmp: tmp, recorded: filepath.Join(dir, "recorded"), handed: filepath.Join(dir, "handed"),
		windows: filepath.Join(dir, "windows"), worktrees: filepath.Join(dir, "worktrees"), unmerged: filepath.Join(dir, "unmerged"),
		github: &gitHub{mergeStates: map[int]string{}, failedRuns: map[int]string{}, recorded: filepath.Join(dir, "recorded")},
	}
	bin := filepath.Join(dir, "bin")
	for _, d := range []string{bin, s.checkout, s.ledger, s.tmp, filepath.Join(dir, "config", "prs")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	record := fmt.Sprintf("printf '%%s\\n' \"$(basename \"$0\")\" \"cwd=$(pwd)\" \"$@\" >> %q\n", s.recorded)
	posted := fmt.Sprintf("for a; do [ \"$prev\" = --body-file ] && cat \"$a\" >> %q; prev=$a; done\n", s.recorded)
	scripts := map[string]string{
		"gh": "#!/bin/sh\n" + record + `case "$1 $2" in
'pr merge')
  if [ "$3" = 13 ]; then
    echo 'X Pull request acme/widget#13 is not mergeable: the base branch policy prohibits the merge.' >&2
    echo 'To have the pull request merged after all the requirements have been met, add the ` + "`--auto`" + ` flag.' >&2
    exit 1
  fi
  sleep 1; exit 0 ;;
'pr close'|'pr update-branch'|'pr ready'|'run rerun') exit 0 ;;
'pr comment') ` + posted + ` exit 0 ;;
'run view') printf 'test\tRun go test\t2026-11-07T09:01:00Z --- FAIL: TestFetch (30.00s)\n'; exit 0 ;;
esac
echo 'no oauth token found for github.com' >&2
exit 1
`,
		"bbkt": "#!/bin/sh\n" + record + `case "$1 $2" in
'pr merge') exit 0 ;;
'pr comment') ` + posted + ` exit 0 ;;
'pr view')
  [ -f "` + filepath.Dir(listed) + `/bbkt-view-$3.json" ] && exec cat "` + filepath.Dir(listed) + `/bbkt-view-$3.json"
  echo "error: bitbucket 404 on /projects/FIN/repos/ledger/pull-requests/$3: Pull request $3 does not exist in FIN/ledger." >&2
  exit 1 ;;
esac
` + fmt.Sprintf("cat %q\n", listed),
		"tmux": "#!/bin/sh\n" + record + "case \"$*\" in *automatic-rename}*) printf 'prs\\t0\\n' ;; esac\n" +
			fmt.Sprintf("case \"$1\" in new-window) while [ \"$1\" != -n ]; do shift; done; printf '%%s\\n' \"$2\" >> %[1]q ;; list-windows) cat %[1]q 2>/dev/null ;; esac\n", s.windows),
		"claude": "#!/bin/sh\n" + record,
		// A merge conflicts in two files, and the catch-up merge stops with what the unmerged
		// file holds unmerged, keeping a MERGE_HEAD in the worktree until it is committed.
		"git": "#!/bin/sh\n" + record + fmt.Sprintf(`case "$1 $2" in
'merge-tree --write-tree') printf '%%s\n' 4b825dc642cb6eb9a060e54bf8d69288fbee4904 cache/cache.go cache/stats.go '' 'CONFLICT (content): Merge conflict in cache/cache.go'; exit 1 ;;
'worktree add') mkdir -p "$5"; printf 'worktree %%s\n' "$5" >> %[1]q; exit 0 ;;
'worktree list') cat %[1]q 2>/dev/null; exit 0 ;;
'worktree remove') rm -rf "$3"; sed -i "\#^worktree $3\$#d" %[1]q; exit 0 ;;
'merge --no-ff') : > MERGE_HEAD; exit 1 ;;
'merge --continue'|'merge --abort') rm -f MERGE_HEAD; exit 0 ;;
'log --oneline') printf '%%s\n' '9f8e7d6 chore: merge add-cache into cache-metrics' '4c5d6e7 Add the cache'; exit 0 ;;
'symbolic-ref --quiet') exit 1 ;;
'rev-parse --git-common-dir') mkdir -p .git; echo .git; exit 0 ;;
esac
case "$*" in
*--diff-filter=U*) cat %[2]q 2>/dev/null; exit 0 ;;
'rev-parse --verify --quiet MERGE_HEAD') [ -f MERGE_HEAD ]; exit ;;
'merge-base --is-ancestor refs/remotes/origin/pr/'*' origin/'*) exit 1 ;;
esac
`, filepath.Join(dir, "worktree-list"), s.unmerged) +
			"case \"$*\" in 'rev-parse --verify --quiet " + rebasedAway + "^{commit}') exit 1 ;; esac\n" +
			"[ \"$1\" = rev-parse ] && echo " + fetchedHead + "\n" +
			`case " $* " in *' diff '*) for a; do last=$a; done; cat "` + filepath.Dir(listed) + `/pull-request-${last##*/pr/}.diff" 2>/dev/null ;; esac` + "\nexit 0\n",
		"nvim": "#!/bin/sh\n" + record + fmt.Sprintf(`printf '%%s\n' "PRS_DIFF_DOCUMENT=$PRS_DIFF_DOCUMENT" "PRS_DIFF_THREADS=$PRS_DIFF_THREADS" >> %[1]q
while [ $# -gt 0 ]; do [ "$1" = -S ] && cat "$2" >> %[4]q; shift; done
[ -n "$PRS_DIFF_DOCUMENT" ] && cp "$PRS_DIFF_DOCUMENT" %[2]q && cp "$PRS_DIFF_THREADS" %[3]q; exit 0
`, s.recorded, s.handed+".md", s.handed+".threads.json", s.handed+".vim"),
		"editor": "#!/bin/sh\n" + record + "printf 'Looks good to me.\\n' > \"$1\"\n",
	}
	for name, script := range scripts {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	registry := fmt.Sprintf(`{"repos": [
		{"name": "widget", "owner": "acme", "path": %q, "status": "active"},
		{"name": "gadget", "owner": "acme", "path": %q, "status": "active"},
		{"name": "ledger", "owner": "FIN", "path": %q, "status": "active", "provider": "bitbucket"}
	]}`, s.checkout, filepath.Join(dir, "gadget"), filepath.Join(dir, "ledger"))
	config := fmt.Sprintf(`repos_registry: %s
window_actions:
  - key: r
    label: claude review
    needs: [claude]
    providers: [github]
    window: "review {repo} #{number}"
    command: claude '/review-pr {number}'
    runs_review_round: true
worktree_root: %s
merge_fixes:
  - key: c
    label: hand to claude
    needs: [claude]
    blockers: [conflicts, behind, failing-checks]
    window: "fix {repo} #{number}"
    command: FIX_WORKTREE={worktree} FIX_LOG={log} claude '/make-mergeable {number} {blocker}'
    row_reads: claude fixing
`, filepath.Join(dir, "repos.json"), s.worktrees)
	files := map[string]string{filepath.Join(dir, "repos.json"): registry, s.config: config}
	for path, body := range files {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s.env = map[string]string{
		"HOME":            dir,
		"PATH":            bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"XDG_CONFIG_HOME": filepath.Join(dir, "config"),
		"TMUX":            filepath.Join(dir, "tmux") + ",1,0",
		"TMUX_PANE":       "%1",
		"EDITOR":          filepath.Join(bin, "editor"),
		"TMPDIR":          s.tmp,
		"XDG_CACHE_HOME":  filepath.Join(dir, "cache"),
		"GH_CONFIG_DIR":   gitHubStandIn(t, s.github),
		"GH_TOKEN":        standInToken,
	}
	return s
}

// diffed says whether a script nvim sourced opens revisions, as prs handed them to gotermboard.
func (s *standIn) diffed(t *testing.T, revisions string) bool {
	t.Helper()
	sourced, _ := os.ReadFile(s.handed + ".vim")
	return strings.Contains(string(sourced), revisions)
}

// handedThreads is the threads file nvim was handed, decoded, and its text for a failure to show.
func (s standIn) handedThreads(t *testing.T) (gotermboard.NvimDiffThreads, string) {
	t.Helper()
	raw, err := os.ReadFile(s.handed + ".threads.json")
	if err != nil {
		t.Fatal(err)
	}
	var threads gotermboard.NvimDiffThreads
	if err := json.Unmarshal(raw, &threads); err != nil {
		t.Fatalf("the threads file is not JSON: %v\n%s", err, raw)
	}
	return threads, string(raw)
}

// ran says whether the stand-ins recorded lines in this order, one argument a line.
func (s standIn) ran(t *testing.T, lines ...string) bool {
	t.Helper()
	recorded, err := os.ReadFile(s.recorded)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(recorded), strings.Join(lines, "\n")+"\n")
}

// called says whether one recorded call of program holds every value among its arguments and
// its cwd= line, in any order. gotermboard writes the flags and their order for tmux and nvim,
// so a test names only the values prs hands it.
func (s standIn) called(t *testing.T, program string, values ...string) bool {
	t.Helper()
	recorded, err := os.ReadFile(s.recorded)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(recorded), "\n")
	var starts []int
	for i := 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "cwd=") {
			starts = append(starts, i-1)
		}
	}
	for i, start := range starts {
		end := len(lines)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		call := lines[start:end]
		if call[0] == program && !slices.ContainsFunc(values, func(value string) bool { return !slices.Contains(call[1:], value) }) {
			return true
		}
	}
	return false
}

// run runs the built prs with args in the stand-in's environment, and returns its stdout,
// its stderr and its exit status.
func (s standIn) run(t *testing.T, args ...string) (string, string, int) {
	ctx := t.Context()
	t.Helper()
	cmd := exec.CommandContext(ctx, tuidrive.Build(t, "."), args...)
	cmd.Env = []string{}
	for name, value := range s.env {
		cmd.Env = append(cmd.Env, name+"="+value)
	}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()
}

// The snapshot holds what the board draws: the people's open pull requests, then the bots',
// under pull_requests, and those closed within --since, newest first, under recently_closed.
func TestTheSnapshotReadsBothProvidersSortsPeopleFirstAndFindsAParentByRepoAndBranch(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	out, said, code := s.run(t, "tui", "--json", "--since", "2026-11-01")
	if code != 0 {
		t.Fatalf("prs tui --json exited %d: %s", code, said)
	}
	var snap board.Snapshot
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatal(err)
	}
	var rows map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"pull_requests", "recently_closed"} {
		if err := schemaIn(t, "list.schema.json").Validate(decoded(t, string(rows[key]))); err != nil {
			t.Errorf("prs tui --json's %s break list.schema.json: %v", key, err)
		}
	}
	var got []string
	for _, row := range slices.Concat(snap.PullRequests, []board.Row{{}}, snap.RecentlyClosed) {
		if row.Number == 0 {
			got = append(got, "recently_closed:")
			continue
		}
		stacked := 0
		if row.StackedOn != nil {
			stacked = *row.StackedOn
		}
		bot := "unknown"
		if row.Bot != nil {
			bot = fmt.Sprint(*row.Bot)
		}
		got = append(got, fmt.Sprintf("%s#%d %s %s into %s bot=%s stacked_on=%d", row.Slug, row.Number, row.State, row.Branch, row.Base, bot, stacked))
	}
	// gadget#5 targets a branch only widget has. bbkt's listing types no bot, so its row sits
	// with the people's.
	want := []string{
		"FIN/ledger#4 OPEN feature/ledger-export into develop bot=unknown stacked_on=0",
		"acme/widget#12 OPEN add-cache into main bot=false stacked_on=0",
		"acme/gadget#5 OPEN tidy into add-cache bot=false stacked_on=0",
		"acme/widget#13 OPEN cache-metrics into add-cache bot=true stacked_on=12",
		"recently_closed:",
		"acme/widget#9 MERGED log-misses into main bot=false stacked_on=0",
		"acme/gadget#8 CLOSED bump-linter into main bot=true stacked_on=0",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// schemaIn is the schema in the named file under cmd/prs, compiled to check dates as dates.
func schemaIn(t *testing.T, file string) *jsonschema.Schema {
	t.Helper()
	raw, err := os.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	return schemaFrom(t, file, raw)
}

// schemaFrom compiles the schema raw holds, naming it file.
func schemaFrom(t *testing.T, file string, raw io.Reader) *jsonschema.Schema {
	t.Helper()
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	if err := compiler.AddResource(file, decodedFrom(t, raw)); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile(file)
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func decoded(t *testing.T, document string) any {
	t.Helper()
	return decodedFrom(t, strings.NewReader(document))
}

func decodedFrom(t *testing.T, r io.Reader) any {
	t.Helper()
	value, err := jsonschema.UnmarshalJSON(r)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

// The schema is what a program reading --json is pointed at, so the rows must fit theirs, and
// the settings that chose the repos must fit the config's. A provider that cannot be read must say so on the table's first line without taking the
// other provider's rows with it.
func TestListPrintsRowsTheSchemaHoldsAndNamesAProviderItCouldNotRead(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	out, said, code := s.run(t, "list", "--json")
	if code != 0 {
		t.Fatalf("prs list --json exited %d: %s", code, said)
	}
	if err := schemaIn(t, "list.schema.json").Validate(decoded(t, out)); err != nil {
		t.Errorf("prs list --json breaks list.schema.json: %v\n%s", err, out)
	}
	if !strings.Contains(out, `"merge_state_status": "BEHIND"`) || !strings.Contains(out, `"merge_state_status": null`) {
		t.Errorf("want GitHub's merge state on its rows and null on bbkt's:\n%s", out)
	}
	out, said, code = s.run(t, "config", "show", "--json")
	if code != 0 {
		t.Fatalf("prs config show --json exited %d: %s", code, said)
	}
	if err := schemaIn(t, "config.schema.json").Validate(decoded(t, out)); err != nil {
		t.Errorf("prs config show --json breaks config.schema.json: %v\n%s", err, out)
	}

	s.env["GH_TOKEN"] = ""
	out, _, code = s.run(t, "list")
	first, rest, _ := strings.Cut(out, "\n")
	if code != 1 || !strings.Contains(first, "gh is not logged in to github.com") ||
		!strings.Contains(rest, "ledger") || strings.Contains(rest, "widget") {
		t.Errorf("logged out, prs list exited %d and printed:\n%s", code, out)
	}
}

// A registry whose only repo is a Bitbucket one not checked out here reads nothing and
// leaves that repo's pull requests out. A script reads an empty array, which jq iterates,
// and an exit status saying the array is not the whole.
func TestListPrintsAnEmptyArrayAndExits1WhenARepoIsLeftOut(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	registry := filepath.Join(t.TempDir(), "repos.json")
	if err := os.WriteFile(registry, []byte(`{"repos": [{"name": "ledger", "owner": "FIN", "status": "active", "provider": "bitbucket"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s.env["PRS_REPOS_REGISTRY"] = registry
	out, said, code := s.run(t, "list", "--json")
	if out != "[]\n" || code != 1 || !strings.Contains(said, "bitbucket: not checked out here, so not read: FIN/ledger") {
		t.Errorf("prs list --json exited %d and printed %q, saying %q", code, out, said)
	}
}

// The board draws a group each for the people's open pull requests, the apps', and those merged
// or closed within --since, with each state a word that reads with color off. On a wide screen
// the cursor's document shows with the list and follows the cursor, and enter opens it full
// screen, or on a group's header folds the group.
func TestTheBoardReadsEachStateInWordsShowsTheDocumentWithTheListAndRunsAKeyTheConfigAdds(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	s.env["NO_COLOR"] = "1"
	term := tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui", "--since", "2026-11-01"}, Env: s.env, Cols: 378, Rows: 91})
	for _, words := range []string{
		"checks passing", "checks failing", "checks not run",
		"review required", "review 2 posted", "bot acme-automation",
	} {
		term.WaitFor(words)
	}
	for _, pattern := range []string{
		headed("people", 3), headed("bots", 1), headed("recently closed", 2),
		"behind .*Cache the widget lookups", "draft .*Tidy the gadget", "conflicts .*Count cache hits",
		"merged .*Log the widget misses", "closed .*Bump the gadget's linter",
	} {
		term.WaitForPattern(pattern)
	}

	term.Press("g", "j", "j")
	// The board read the pull request's own detail after its listing landed, and its document
	// shows while the table's column titles do.
	term.WaitFor("mona approved at 9e8d7c6")
	term.WaitFor("acme/widget #12 · opened by octo")
	term.WaitFor("BRANCH")
	term.Press("j", "j", "j")
	term.WaitFor("Counts the hits the cache in #12 takes.")
	term.WaitGone("Caches the widget lookups for a minute.")
	term.Press("G")
	term.WaitFor("It is closed, so its review, checks, files and comments are not read")
	term.Press("[", "enter")
	term.WaitGone("Log the widget misses")
	term.WaitForPattern(headed("recently closed", 2))
	// The Reader takes the whole screen, so the table's column titles leave it and #12's
	// document stays.
	term.Press("g", "j", "j", "enter")
	term.WaitGone("BRANCH")
	term.WaitFor("acme/widget #12 · opened by octo")
	term.Press("esc")

	term.Press("r")
	term.WaitFor("opened review widget #12 in a tmux window")
	// Bubble Tea runs tmux info itself to learn the terminal's colors, so the window is one
	// call among those recorded.
	if !s.called(t, "tmux", "review widget #12", s.checkout, "claude '/review-pr 12'") {
		t.Error("r did not open the review's tmux window in the checkout")
	}

	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}
}

// A pull request's newest Claude review round reads on its row: its finding counts once its
// round comment posts, unfinished where its reviews stopped before one did, and reviewed where
// the newest review is of a version prs does not read. Its document's Review section, after
// Description, reads the synthesis and each finding from the reviews' JSON, shows a review it
// cannot read whole, and leaves the round's posts out of Comments. The window r opens reads
// running until tmux lists it no more.
func TestEachRowReadsItsNewestReviewRoundAndItsDocumentHoldsTheRound(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	s.github.withRounds()
	s.env["NO_COLOR"] = "1"
	if err := os.MkdirAll(filepath.Join(filepath.Dir(s.checkout), "gadget"), 0o755); err != nil {
		t.Fatal(err)
	}
	term := tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui"}, Env: s.env, Cols: 300, Rows: 40})
	term.WaitForPattern(underRow("Count cache hits", "claude 5 correctness · 3 design · 4 prose"))
	term.WaitForPattern(underRow("Tidy the gadget", "claude unfinished"))
	term.WaitForPattern(underRow("Cache the widget lookups", "claude reviewed"))

	// d hands nvim the whole document, which the stand-in nvim keeps. The people's rows run
	// ledger #4, widget #12 and gadget #5, then widget #13 under the bots' header.
	documents := map[string]string{}
	for _, row := range []struct {
		name string
		keys []string
	}{{"widget #12", []string{"g", "j", "j"}}, {"gadget #5", []string{"j"}}, {"widget #13", []string{"j", "j"}}} {
		term.Press(row.keys...)
		term.Press("d")
		term.WaitFor("closed the diff of " + row.name)
		document, err := os.ReadFile(s.handed + ".md")
		if err != nil {
			t.Fatal(err)
		}
		documents[row.name] = string(document)
	}
	for row, wants := range map[string][]string{
		"widget #12": {
			"# Review\n\n## G1 · pr-review v7 · ", "_prs reads pr-review v6, and this one's marker names v7, so it shows whole._",
			"<!-- pr-review v7 reviewer=G1 ",
		},
		"gadget #5": {
			"# Review\n\nRound 1 of `7d8516d` stopped " + gotermboard.Ago(2*time.Hour) + " ago, before its round comment posted. Running a review again continues it. " +
				"system-design, stale-prose and code-architecture raised 7 findings: 2 correctness · 2 design · 3 prose.",
		},
		"widget #13": {
			"# Review\n\nRound 1 of `7d8516d` finished ",
			"## pr-review-round v6 · mallory · ",
			"_mallory is neither an app on the repo nor someone who can write to it, so it shows whole._",
			"system-design, stale-prose, code-architecture, failure-paths, contracts and G1 raised 12 findings: 5 correctness · 3 design · 4 prose. useless-test and patterns found nothing.",
			"## Synthesis\n\n### synthesis.1 · Design and architecture\n\nExplains `G1.1` · `system-design.1` · `contracts.1` · `failure-paths.1`.",
			"### One defect, raised more than once\n\n- `G1.2` · `stale-prose.2`: README.md:129",
			"## Correctness\n\n### system-design.1 · ",
			"### G1.1 · `internal/pullrequests/diff.go:205`\n\nAlso `internal/pullrequests/pullrequest.go:156` · ",
		},
	} {
		for _, want := range wants {
			if !strings.Contains(documents[row], want) {
				t.Errorf("%s's document should hold %q:\n%s", row, want, documents[row])
			}
		}
	}
	finished := documents["widget #13"]
	if review := strings.Index(finished, "# Review"); review < strings.Index(finished, "# Description") || review > strings.Index(finished, "# Checks") {
		t.Errorf("the Review section should sit between Description and Checks:\n%s", finished)
	}
	if n := strings.Count(finished, "splits the user's keystrokes with a hidden ssh prompt"); n != 1 {
		t.Errorf("G1.1 should read once, in the Review section and not again in Comments, not %d times", n)
	}

	// The cursor is on #13, whose round finished before r opened a window for another.
	term.Press("r")
	term.WaitFor("opened review widget #13 in a tmux window")
	term.WaitForPattern(underRow("Count cache hits", "claude running"))
	if err := os.WriteFile(s.windows, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	term.WaitForPattern(underRow("Count cache hits", "claude 5 correctness · 3 design · 4 prose"))
	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}
}

// A row whose head moved past the commit its newest review read counts the commits since, and
// i opens nvim's diff from that commit to the head. One reviewed by nobody, and one whose
// reviewed commit a rebase took off the branch, open the whole diff, and the footer says why.
// Bitbucket's reviews are not read, so i refuses there and starts nothing.
func TestARowCountsTheCommitsSinceItsReviewAndIDiffsOnlyThoseOrTheWholeDiffWithWhy(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	s.github.withPushes()
	s.env["NO_COLOR"] = "1"
	if err := os.MkdirAll(filepath.Join(filepath.Dir(s.checkout), "gadget"), 0o755); err != nil {
		t.Fatal(err)
	}
	term := tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui"}, Env: s.env, Cols: 300, Rows: 40})
	term.WaitForPattern(underRow("Cache the widget lookups", "2 commits since review"))
	term.WaitForPattern(underRow("Count cache hits", "rebased since review"))
	term.WaitFor("Export the ledger as CSV")

	// The people's rows run ledger #4, widget #12 and gadget #5, then widget #13 under the
	// bots' header.
	term.Press("g", "j", "i")
	term.WaitForPattern("bitbucket.*#4")
	if s.ran(t, "git", "cwd="+s.ledger, "fetch", "--quiet", "--force", "origin") || s.ran(t, "nvim", "cwd="+s.ledger) {
		t.Error("i on a Bitbucket row should fetch nothing and open no nvim")
	}
	term.Press("j", "i")
	term.WaitForPattern("diff of widget #12.*9e8d7c6")
	reviewed := "9e8d7c6b5a4f3e2d1c0b9a8f7e6d5c4b3a291807"
	if !s.ran(t, "git", "cwd="+s.checkout, "fetch", "--quiet", "--force", "origin", "pull/12/head:refs/remotes/origin/pr/12") ||
		!s.ran(t, "git", "cwd="+s.checkout, "merge-base", "--is-ancestor", reviewed, "refs/remotes/origin/pr/12") ||
		!s.ran(t, "git", "cwd="+s.checkout, "merge-base", reviewed, "origin/main") ||
		!s.diffed(t, reviewed+"..refs/remotes/origin/pr/12") {
		t.Error("i should fetch the head as d does, find the reviewed commit on it, and diff from that commit to the head")
	}
	// The diff's left side is the reviewed commit's copy, where a LEFT thread's line does not count.
	handed, raw := s.handedThreads(t)
	if handed.Diff != gotermboard.NvimDiffSinceReview || handed.Base != reviewed || handed.ThreadsLeftOut != 1 {
		t.Errorf("the threads file should name the diff since the reviewed commit and count one thread left out:\n%s", raw)
	}
	if len(handed.Threads) == 0 || slices.ContainsFunc(handed.Threads, func(thread gotermboard.NvimDiffThread) bool { return thread.Side != "RIGHT" }) {
		t.Errorf("the threads file should hold the RIGHT threads and leave the LEFT one out:\n%s", raw)
	}

	// Nothing on #5's row says its detail landed, so its document beside the list does.
	term.Press("j")
	term.WaitFor("acme/gadget #5 · opened by")
	term.WaitGone("Reading.")
	if regexp.MustCompile(underRow("Tidy the gadget", "since review")).MatchString(term.Frame().Text()) {
		t.Errorf("a row nobody reviewed should name no commits since review:\n%s", term.Frame().Text())
	}
	term.Press("i")
	term.WaitForPattern("whole diff of gadget #5")
	term.Press("j", "j", "i")
	term.WaitForPattern("whole diff of widget #13.*5ca1ab1")
	for _, whole := range []string{"origin/add-cache...refs/remotes/origin/pr/5", "origin/add-cache...refs/remotes/origin/pr/13"} {
		if !s.diffed(t, whole) {
			t.Errorf("i should open the whole diff, %s, where it has no reviewed commit on the branch", whole)
		}
	}

	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}
}

// A small pull request's diff reads whole in its document, a file to a heading the Reader's
// ] lands on, sent by GitHub, or diffed in its checkout for Bitbucket, whose client has no
// diff. A large one's section names its size and d. Nothing here starts nvim.
func TestTheDiffSectionShowsASmallDiffWholeAndNamesALargeOnesSize(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	// Its listing reads conflicts, and its own read ready, so m asks to merge it.
	s.github.readsAs(13, "CLEAN")
	term := tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui"}, Env: s.env, Cols: 360, Rows: 40})
	term.WaitForPattern(headed("people", 3))
	term.WaitFor(" #5")

	// The people's rows run ledger #4, widget #12 and gadget #5, oldest first, under their
	// header, and widget #13 sits under the bots'.
	term.Press("g", "j")
	term.WaitFor("5 lines changed in 1 file at 1a2b3c4, read in the checkout here.")
	term.Press("j")
	term.WaitFor("1017 lines changed, more than the 300 this section shows whole. d opens the whole diff in nvim.")
	term.Press("j")
	term.WaitFor("8 lines changed in 1 file at 0f1e2d3, read from github.")
	term.Press("j", "j")
	term.WaitFor("27 lines changed in 3 files at a1b2c3d, read from github.")

	// Full screen, ] lands on each heading: Description, Checks, Files and Diff, then a file each.
	term.Press("enter", "]", "]", "]", "]", "]")
	term.WaitGone("27 lines changed in 3 files")
	term.WaitFor("c.stats.hits.Add(1)")
	term.Press("]")
	term.WaitGone("c.stats.hits.Add(1)")
	term.WaitFor("HitRate is the share of reads the cache answered")
	term.Press("esc", "m")
	term.WaitFor("merge acme/widget #13 — Count cache hits? [Y/n]")
	term.Press("enter")
	term.WaitFor("gh could not merge #13")
	if !s.ran(t, "pr", "merge", "13", "--repo", "acme/widget", "--merge", "--match-head-commit", "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678") {
		t.Error("a merge after reading the Diff section should pin the head that section showed")
	}
	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}
	if s.ran(t, "nvim") {
		t.Error("reading a diff in its document should start no nvim")
	}
	// Opened on checked-out repos with no key pressed, the board fetches nothing into a GitHub
	// checkout and only the pull request's own ref into a Bitbucket one, so origin/<base> stays put.
	if s.ran(t, "git", "cwd="+s.checkout, "fetch") {
		t.Error("a GitHub pull request's diff should come from GitHub, with nothing fetched into its checkout")
	}
	if !s.ran(t, "git", "cwd="+s.ledger, "fetch", "--quiet", "--force", "--no-write-fetch-head", "--no-auto-maintenance",
		"origin", "feature/ledger-export:refs/remotes/origin/pr/4") || s.ran(t, "origin", "develop") {
		t.Error("a Bitbucket pull request's diff should fetch its head into its own ref and leave origin/develop alone")
	}
}

// A key that acts leaves prs on the list, and a row merged here moves to recently closed at
// once, though the stand-in's search still lists it open, as GitHub's does for a while.
func TestEveryKeyThatActsLeavesPrsOnTheListAndAMergedRowMovesToRecentlyClosedAtOnce(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	// The listing reads #12 behind and #13 conflicting, and each one's own read ready, so m asks
	// to merge each.
	s.github.readsAs(12, "CLEAN")
	s.github.readsAs(13, "CLEAN")
	term := tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui", "--since", "2026-11-01"}, Env: s.env, Cols: 140, Rows: 30})
	term.WaitForPattern(headed("people", 3))
	term.WaitForPattern(headed("recently closed", 2))

	// The people's rows run ledger #4, widget #12 and gadget #5, oldest first, under their
	// header, and widget #13 sits under the bots'.
	term.Press("g", "j", "c")
	term.WaitFor("commented on FIN/ledger #4")
	if !s.ran(t, "bbkt", "cwd="+s.ledger, "pr", "comment", "create", "4", "--body-file") || !s.ran(t, "Looks good to me.") {
		t.Error("c on a Bitbucket row should post what the editor wrote through bbkt, in its checkout")
	}

	term.Press("j", "m")
	term.WaitFor("merge acme/widget #12 — Cache the widget lookups? [Y/n]")
	term.Press("enter")
	term.WaitFor("merging acme/widget #12")
	term.Press("m")
	term.WaitFor("prs will not merge acme/widget #12, because merging acme/widget #12 is still under way")
	term.WaitFor("merged acme/widget #12")
	term.WaitForPattern(headed("recently closed", 3))
	term.WaitForPattern("merged .*Cache the widget lookups")
	if recorded, _ := os.ReadFile(s.recorded); strings.Count(string(recorded), "pr\nmerge\n12\n") != 1 {
		t.Error("m pressed while a merge is under way should not send a second merge")
	}
	// The cursor moved on to the next open row in the people's group, a draft, whose menu names it.
	term.Press("m")
	term.WaitFor("fix acme/gadget #5 — Tidy the gadget?")
	term.Press("esc")

	// The listing reads #13 conflicting, so m reads it again before it asks.
	term.Press("g", "j", "j", "j", "j", "m")
	term.WaitFor("merge acme/widget #13 — Count cache hits? [Y/n]")
	term.Press("enter")
	term.WaitFor("gh could not merge #13: X Pull request acme/widget#13 is not mergeable")
	term.Press("x")
	term.WaitFor("close acme/widget #13 — Count cache hits? [y/N]")
	term.Press("enter")
	term.WaitFor("did not close acme/widget #13")
	if s.ran(t, "pr", "close") {
		t.Error("enter alone should leave the pull request open")
	}

	term.Press("d")
	term.WaitFor("closed the diff of widget #13")
	if !s.ran(t, "git", "cwd="+s.checkout, "fetch", "--quiet", "--force", "origin", "pull/13/head:refs/remotes/origin/pr/13") {
		t.Error("d should fetch the head into its own ref in the checkout")
	}
	if !s.called(t, "nvim", "cwd="+s.checkout, filepath.Join(s.tmp, "prs-diff-widget-13.sock")) ||
		!s.diffed(t, "origin/add-cache...refs/remotes/origin/pr/13") {
		t.Error("d should diff three-dot against the base the listing reports, in the checkout")
	}
	// An nvim config shows the pull request beside the diff from the files the variables name.
	document, _ := os.ReadFile(s.handed + ".md")
	if !strings.HasPrefix(string(document), "# Count cache hits\n\n") || !strings.Contains(string(document), "Counts the hits the cache in #12 takes.") {
		t.Errorf("nvim should be handed the title over the pull request's document:\n%s", document)
	}
	handed, raw := s.handedThreads(t)
	if err := schemaFrom(t, "nvim-diff-threads.schema.json", bytes.NewReader(gotermboard.NvimDiffThreadsSchema)).Validate(decoded(t, raw)); err != nil {
		t.Errorf("the threads file breaks gotermboard's nvim-diff-threads.schema.json: %v\n%s", err, raw)
	}
	if handed.Base != "origin/add-cache" || !slices.ContainsFunc(handed.Threads, func(thread gotermboard.NvimDiffThread) bool {
		return thread.Line != nil && *thread.Line == 14 && thread.Side == "RIGHT"
	}) {
		t.Errorf("the threads file should name the diff's base and each thread's line and side:\n%s", raw)
	}
	// A program split into the window reads the pull request off its name.
	if !s.called(t, "tmux", "diff widget #13") || !s.called(t, "tmux", "prs") {
		t.Error("d should name prs's tmux window for the diff while nvim has it, then give its name back")
	}
	term.Press("m")
	term.WaitFor("merge acme/widget #13 — Count cache hits? [Y/n]")
	term.Press("enter")
	term.WaitFor("gh could not merge #13")
	if !s.ran(t, "pr", "merge", "13", "--repo", "acme/widget", "--merge", "--match-head-commit", fetchedHead) {
		t.Error("a merge after d should pin the head d fetched")
	}
	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}
}

// A merge GitHub refuses reads the pull request again, and where it now conflicts opens the
// fix menu under gh's words, naming the files git finds conflicting before anything is checked
// out. n merges the base into the head in a worktree of its own and hands its conflicts to
// nvim. A path left unmerged offers the configured fix, which opens behind the board and marks
// the row while its window is open. With nothing left unmerged, prs commits the merge, and
// enter pushes it with no force.
func TestARefusedMergeOpensTheFixMenuOnItsConflictsWhichMergeTheBaseInAWorktreeAndPush(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	s.github.readsAs(13, "CLEAN")
	term := tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui"}, Env: s.env, Cols: 140, Rows: 40})
	term.WaitForPattern(headed("people", 3))

	term.Press("g", "j", "j", "j", "j", "j", "m")
	term.WaitFor("merge acme/widget #13 — Count cache hits? [Y/n]")
	s.github.readsAs(13, "DIRTY")
	term.Press("enter")
	term.WaitFor("gh could not merge #13: X Pull request acme/widget#13 is not mergeable")
	term.WaitFor("It conflicts with add-cache in 2 files:")
	term.WaitFor("cache/stats.go")
	term.WaitFor("resolve in nvim: merge origin/add-cache into it")
	if !s.ran(t, "merge-tree", "--write-tree", "--name-only", "origin/add-cache") {
		t.Error("the menu should name the conflicting files from git merge-tree, against the base")
	}

	worktree := filepath.Join(s.worktrees, "github", "acme", "widget", "pr-13-catch-up")
	writeFile(t, s.unmerged, "cache/cache.go\n")
	term.Press("n")
	term.WaitFor("1 path still unmerged in ~/worktrees/github/acme/widget/pr-13-catch-up:")
	if !s.ran(t, "git", "cwd="+s.checkout, "fetch", "--quiet", "origin", "+refs/heads/cache-metrics:refs/remotes/origin/cache-metrics") ||
		!s.ran(t, "git", "cwd="+s.checkout, "worktree", "add", "--quiet", "--detach", worktree, "refs/remotes/origin/cache-metrics") ||
		!s.ran(t, "git", "cwd="+worktree, "merge", "--no-ff", "-m", "chore: merge add-cache into cache-metrics", "origin/add-cache") ||
		!s.called(t, "nvim", "cwd="+worktree, filepath.Join(s.tmp, "prs-diff-widget-13.sock")) ||
		!s.called(t, "tmux", "diff widget #13") {
		t.Error("n should merge the base into the head branch in a detached worktree, then open nvim there under the diff's window name")
	}

	term.Press("c")
	term.WaitForPattern(underRow("Count cache hits", "claude fixing"))
	// -d is what opens the window behind the board.
	if !s.called(t, "tmux", "-d", "fix widget #13", s.checkout,
		"FIX_WORKTREE="+worktree+" FIX_LOG='' claude '/make-mergeable 13 conflicts'") {
		t.Error("c should open the configured fix behind the board, handed the worktree")
	}

	removeFile(t, s.unmerged)
	term.Press("f")
	term.WaitFor("A merge of origin/add-cache into it stopped on its conflicts in ~/worktrees/github/acme/widget/pr-13-catch-up.")
	term.Press("n")
	term.WaitFor("2 commits to push to cache-metrics from ~/worktrees/github/acme/widget/pr-13-catch-up:")
	term.WaitFor("9f8e7d6 chore: merge add-cache into cache-metrics")
	if recorded, _ := os.ReadFile(s.recorded); strings.Count(string(recorded), "nvim\ncwd="+worktree+"\n") != 2 || !s.ran(t, "git", "cwd="+worktree, "merge", "--continue") {
		t.Error("nvim exiting with nothing unmerged should commit the merge")
	}
	term.WaitFor("push the merge to cache-metrics? [Y/n]")
	term.Press("enter")
	term.WaitFor("pushed 1a2b3c4 to cache-metrics, merging origin/add-cache into acme/widget #13")
	recorded, _ := os.ReadFile(s.recorded)
	_, afterPush, _ := strings.Cut(string(recorded), "push\n--quiet\norigin\nHEAD:refs/heads/cache-metrics\n")
	if !s.ran(t, "git", "cwd="+worktree, "push", "--quiet", "origin", "HEAD:refs/heads/cache-metrics") || strings.HasPrefix(afterPush, "-") || fileExists(worktree) {
		t.Error("enter should push the merge with no force flag, then remove the worktree")
	}

	// A merge left stopped, once the pull request reads ready, is still offered for removal.
	writeFile(t, s.unmerged, "cache/cache.go\n")
	term.Press("f")
	term.WaitFor("resolve in nvim: merge origin/add-cache into it")
	term.Press("n")
	term.WaitFor("1 path still unmerged in ~/worktrees/github/acme/widget/pr-13-catch-up:")
	term.Press("esc")
	s.github.readsAs(13, "CLEAN")
	term.Press("f")
	term.WaitFor("A merge of origin/add-cache into it stopped on its conflicts in ~/worktrees/github/acme/widget/pr-13-catch-up.")
	term.WaitFor("abort the merge stopped in ~/worktrees/github/acme/widget/pr-13-catch-up")
	term.Press("a")
	term.WaitFor("aborted the merge of origin/add-cache into acme/widget #13 and removed ~/worktrees/github/acme/widget/pr-13-catch-up")
	if !s.ran(t, "git", "cwd="+worktree, "merge", "--abort") || fileExists(worktree) {
		t.Error("a should abort the merge left stopped, then remove the worktree")
	}
	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}
}

// A branch behind its base updates on GitHub, a draft is marked ready, and failing checks show
// their log on the Reader, rerun, or go to the configured fix with the log's path.
func TestTheFixMenuUpdatesABranchReadiesADraftAndReadsOrRerunsFailingChecks(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	s.github.readsAs(13, "UNSTABLE")
	s.github.failsIn(13, "2401")
	term := tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui"}, Env: s.env, Cols: 140, Rows: 40})
	term.WaitForPattern(headed("people", 3))

	term.Press("g", "j", "j", "m")
	term.WaitFor("Its branch is behind main")
	term.WaitFor("update the branch: gh pr update-branch merges main into it on GitHub")
	term.Press("u")
	term.WaitFor("merged main into the branch of acme/widget #12 on GitHub")
	if !s.ran(t, "pr", "update-branch", "12", "--repo", "acme/widget") || s.ran(t, "pr", "update-branch", "12", "--repo", "acme/widget", "--rebase") {
		t.Error("u should merge main into the branch through gh, with no --rebase")
	}

	term.Press("j", "f")
	term.WaitFor("It is a draft, which GitHub does not merge.")
	term.Press("r")
	term.WaitFor("marked acme/gadget #5 ready for review")
	if !s.ran(t, "pr", "ready", "5", "--repo", "acme/gadget") {
		t.Error("r should mark the draft ready through gh")
	}

	term.Press("j", "j", "f")
	term.WaitFor("Its checks fail: test.")
	term.WaitFor("merge anyway: GitHub merges it with these checks failing")
	term.WaitFor("read the failing log: gh run view on run 2401")
	term.Press("l")
	term.WaitFor("--- FAIL: TestFetch")
	if !s.ran(t, "run", "view", "2401", "--log-failed", "--repo", "acme/widget") {
		t.Error("l should read the failed run's log through gh")
	}
	term.Press("esc", "f")
	term.WaitFor("Its checks fail: test.")
	term.Press("r")
	term.WaitFor("reran the failed jobs of acme/widget #13, in run 2401")
	if !s.ran(t, "run", "rerun", "2401", "--failed", "--repo", "acme/widget") {
		t.Error("r should rerun the failed jobs through gh")
	}
	term.Press("f")
	term.WaitFor("Its checks fail: test.")
	term.Press("c")
	term.WaitForPattern(underRow("Count cache hits", "claude fixing"))
	if !s.called(t, "tmux", s.checkout, "FIX_WORKTREE='' FIX_LOG="+filepath.Join(s.tmp, "prs-failing-log-github-acme.widget-13.txt")+" claude '/make-mergeable 13 failing-checks'") {
		t.Error("c should hand the configured fix the failing log's path")
	}
	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}
}

// botQueue is testdata/search.json with widget #13 replaced by five pull requests the bot
// opened, oldest first: #24's checks fail, and the rest are green and clean.
func botQueue(t *testing.T) []byte {
	t.Helper()
	titles := map[int]string{21: "Pin the cache's clock", 22: "Drop the unused widget flag", 23: "Bump the linter", 24: "Retry the flaky fetch", 25: "Sort the widget imports"}
	return editedSearch(t, func(pr map[string]any) []any {
		if pr["number"] != 13.0 {
			return []any{pr}
		}
		var queue []any
		for number := 21; number <= 25; number++ {
			raw, _ := json.Marshal(pr)
			var bot map[string]any
			_ = json.Unmarshal(raw, &bot)
			checks, state := "SUCCESS", "CLEAN"
			if number == 24 {
				checks, state = "FAILURE", "UNSTABLE"
			}
			bot["number"], bot["title"], bot["mergeStateStatus"], bot["mergeable"] = number, titles[number], state, "MERGEABLE"
			bot["headRefOid"], bot["createdAt"] = fmt.Sprintf("%040d", number), fmt.Sprintf("2026-11-0%dT09:00:00Z", number-20)
			bot["commits"] = map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{"state": checks}}}}}
			queue = append(queue, bot)
		}
		return queue
	})
}

// space marks only a green, clean row, and says why it refuses another. m on the marks asks
// once, naming each one it merges and the one it leaves out with why, then merges them in the
// order they draw, each after its own read. #22 reads behind by then, so it is left, named,
// and the rest go on.
func TestOneQuestionMergesEveryMarkedGreenPullRequestInTurnEachAfterItsOwnRead(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	s.github.answer(botQueue(t))
	s.github.readsAs(22, "BEHIND")
	term := tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui", "--since", "2026-11-01"}, Env: s.env, Cols: 160, Rows: 40})
	term.WaitForPattern(headed("bots", 5))
	term.WaitForPattern(headed("people", 3))

	// ] jumps from the people's header to the bots'.
	term.Press("g", "]", "j", "space")
	term.WaitFor("marked acme/widget #21, and m merges the 1 marked")
	term.Press("j", "space", "j", "space", "j", "space")
	term.WaitFor("acme/widget #24 cannot be marked, because its checks are failing, and GitHub reads its merge state as unstable, not ready")
	term.Press("j", "space")
	term.WaitFor("marked acme/widget #25, and m merges the 4 marked")
	if n := strings.Count(term.Frame().Text(), gotermboard.MarkGlyph); n != 4 {
		t.Errorf("4 rows should draw the mark, not %d:\n%s", n, term.Frame().Text())
	}

	term.Press("m")
	term.WaitFor("merge these 4 pull requests? [Y/n]")
	for _, pattern := range []string{
		`merging 4, one at a time`, `acme/widget #21  Pin the cache's clock`, `acme/widget #22  Drop the unused widget flag`,
		`acme/widget #23  Bump the linter`, `acme/widget #25  Sort the widget imports`,
		`leaving out:\s+acme/widget #24  Retry the flaky fetch — its checks are failing`,
	} {
		term.WaitForPattern(pattern)
	}
	before, err := os.ReadFile(s.recorded)
	if err != nil {
		t.Fatal(err)
	}
	term.Press("enter")
	term.WaitForPattern(`merged 3 of 4: acme/widget #21, acme/widget #23, acme/widget #25\. Left acme/widget #22: GitHub reads its merge state as behind,\s+not\s+ready`)

	recorded, _ := os.ReadFile(s.recorded)
	var events []string
	lines := strings.Split(string(recorded[len(before):]), "\n")
	for i, line := range lines {
		switch {
		case line == "pullRequest":
			events = append(events, "read "+lines[i+1])
		case line == "merge" && lines[i-1] == "pr":
			events = append(events, fmt.Sprintf("merge %s pinned to %s", lines[i+1], lines[i+6]))
		}
	}
	want := []string{
		"read 21", "merge 21 pinned to " + fmt.Sprintf("%040d", 21), "read 22",
		"read 23", "merge 23 pinned to " + fmt.Sprintf("%040d", 23), "read 25", "merge 25 pinned to " + fmt.Sprintf("%040d", 25),
	}
	if strings.Join(events, "\n") != strings.Join(want, "\n") {
		t.Errorf("the stand-ins saw:\n%s\nwant each merge after its own read, in the order the rows draw:\n%s", strings.Join(events, "\n"), strings.Join(want, "\n"))
	}
	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}
}

// Another program jumps to a pull request with --pr and gets its screen back on q. A listed
// pull request opens where the list puts it, and a merged one is read on its own and opens
// above the list. Each opens with its document showing and the cursor on it, which a key's
// question naming it proves. On a wide screen the side panel shows it, and the row stays shut.
func TestTuiOpensOnTheNamedPullRequestWithItsDocumentAndQExits0(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	s.github.readsAs(12, "CLEAN")
	term := tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui", "--pr", "acme/widget#12"}, Env: s.env, Cols: 378, Rows: 91})
	term.WaitFor("mona approved at 9e8d7c6")
	if n := strings.Count(term.Frame().Text(), "acme/widget #12 · opened by octo"); n != 1 {
		t.Errorf("#12's document should show once, in the side panel, not %d times:\n%s", n, term.Frame().Text())
	}
	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}

	term = tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui", "--pr", "acme/widget#12"}, Env: s.env, Cols: 140, Rows: 40})
	term.WaitForPattern(headed("people", 3))
	term.WaitFor("Caches the widget lookups for a minute.")
	// With no side panel, a document running past the screen reads full screen, so the table's
	// column titles leave it, and ] brings each heading to the top.
	term.Press("enter")
	term.WaitGone("BRANCH")
	term.Press("]", "]", "]", "]")
	term.WaitGone("Caches the widget lookups for a minute.")
	term.WaitFor("cache/cache.go:14 · unresolved")
	term.Press("esc", "m")
	term.WaitFor("merge acme/widget #12 — Cache the widget lookups? [Y/n]")
	term.Press("n", "enter")
	term.WaitFor("did not merge acme/widget #12")
	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}

	term = tuidrive.Start(t, tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui", "--pr", "https://github.com/acme/widget/pull/7"}, Env: s.env, Cols: 140, Rows: 30})
	term.WaitForPattern(headed("merged", 1))
	term.WaitFor("Pins the schema the widget reads, so a newer one fails loudly.")
	term.Press("space")
	term.WaitForPattern(headed("people", 3))
	term.Press("m")
	term.WaitFor("prs will not merge acme/widget #7, because it is merged already")
	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}
}

// A jump from a merged Bitbucket pull request opens on it by its URL. --json names it as
// opened_on and leaves it out of pull_requests, which holds what the listings read. One bbkt
// cannot read is refused before anything draws.
func TestAMergedBitbucketPullRequestOpensByItsURLAndOneBbktCannotReadIsRefused(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	out, said, code := s.run(t, "tui", "--pr", "https://bitbucket.example.com/projects/FIN/repos/ledger/pull-requests/3/overview", "--json")
	var snap board.Snapshot
	if err := json.Unmarshal([]byte(out), &snap); err != nil || code != 0 {
		t.Fatalf("prs tui --pr <bitbucket URL> --json exited %d, saying %q: %v", code, said, err)
	}
	if on := snap.OpenedOn; on == nil || on.Provider != "bitbucket" || on.Slug != "FIN/ledger" || on.Number != 3 || on.State != "MERGED" {
		t.Errorf("opened_on is %+v, want the merged FIN/ledger #3 on bitbucket", on)
	}
	for _, row := range snap.PullRequests {
		if row.Number == 3 {
			t.Errorf("pull_requests holds #3, which no listing read")
		}
	}

	out, said, code = s.run(t, "tui", "--pr", "FIN/ledger#9", "--json")
	if code != 1 || out != "" || !strings.Contains(said, "bbkt could not read FIN/ledger#9") {
		t.Errorf("prs tui --pr FIN/ledger#9 exited %d and printed %q, saying %q", code, out, said)
	}
}

// refreshEvery sets refresh_every_seconds in the stand-in's config, for the next start.
func (s standIn) refreshEvery(t *testing.T, seconds int) {
	t.Helper()
	raw, err := os.ReadFile(s.config)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for line := range strings.Lines(string(raw)) {
		if !strings.HasPrefix(line, "refresh_every_seconds:") {
			lines = append(lines, line)
		}
	}
	lines = append(lines, fmt.Sprintf("refresh_every_seconds: %d\n", seconds))
	if err := os.WriteFile(s.config, []byte(strings.Join(lines, "")), 0o644); err != nil {
		t.Fatal(err)
	}
}

// widget14Opened is testdata/search.json once widget #13 has left the open pull requests
// and widget #14 has opened.
func widget14Opened(t *testing.T) []byte {
	t.Helper()
	return editedSearch(t, func(pr map[string]any) []any {
		switch pr["number"] {
		case 13.0:
			return nil
		case 12.0:
			opened := maps.Clone(pr)
			opened["number"], opened["title"], opened["createdAt"] = 14, "Expire the widget cache", "2026-11-06T09:00:00Z"
			return []any{opened, pr}
		}
		return []any{pr}
	})
}

// widget12Merged is testdata/search.json once widget #12 has merged, while GitHub's search
// still finds it among the open pull requests, as it does for a while after a merge.
func widget12Merged(t *testing.T) []byte {
	t.Helper()
	return editedSearch(t, func(pr map[string]any) []any {
		if pr["number"] == 12.0 {
			pr["state"], pr["mergedAt"], pr["closedAt"], pr["updatedAt"] = "MERGED", "2026-11-07T09:00:00Z", "2026-11-07T09:00:00Z", "2026-11-07T09:00:00Z"
		}
		return []any{pr}
	})
}

// editedSearch is testdata/search.json with each pull request in it replaced by what edit
// returns for it.
func editedSearch(t *testing.T, edit func(pr map[string]any) []any) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "search.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	search := doc["data"].(map[string]any)["s0"].(map[string]any)
	var nodes []any
	for _, node := range search["nodes"].([]any) {
		nodes = append(nodes, edit(node.(map[string]any))...)
	}
	search["nodes"] = nodes
	raw, err = json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A read lands on the timer and on focus with no key pressed. A pull request a read moves to
// another group, or drops, stays under the cursor in its group until the cursor leaves it,
// named merged or gone. One closed here goes back to its group once a later read lists it
// open. A start whose read fails draws the rows the last run on the same repos kept, and
// names why the read failed.
func TestTheBoardDrawsTheLastListingOfTheSameReposAtOnceThenRereadsOnItsTimerAndOnFocus(t *testing.T) {
	t.Parallel()
	s := newStandIn(t)
	opened := widget14Opened(t)
	s.refreshEvery(t, 1)
	program := tuidrive.Program{Path: tuidrive.Build(t, "."), Args: []string{"tui"}, Env: s.env, Cols: 140, Rows: 30}
	term := tuidrive.Start(t, program)
	term.WaitForPattern(headed("people", 3))
	term.WaitFor(" #13")
	// The rows run ledger #4, widget #12 and gadget #5 under the people's header, then widget
	// #13 under the bots'.
	term.Press("g", "j", "j")
	// x closes #12, then someone reopens it on its page, so the next read lists it open. That
	// read started after the close, so it stands, and #12 returns to the people's group once
	// the cursor leaves it.
	term.Press("x", "y", "enter")
	term.WaitFor("closed acme/widget #12")
	term.WaitForPattern(headed("people", 2))
	term.Press("k")
	term.WaitForPattern(headed("people", 3))
	term.Press("g", "j", "j")
	s.github.answer(widget12Merged(t))
	term.WaitForPattern("merged .*Cache the widget lookups")
	term.WaitForPattern(headed("people", 3))
	term.Press("j")
	term.WaitForPattern(headed("people", 2))
	term.Press("j", "j")
	s.github.answer(opened)
	term.WaitFor("Expire the widget cache")
	term.WaitForPattern("gone .*Count cache hits")
	term.Press("m")
	term.WaitFor("prs will not merge acme/widget #13, because no read lists it any more")
	term.Press("k")
	term.WaitGone("Count cache hits")
	term.Press("q")
	term.WaitExit()

	// GitHub fails from the start, so only the first run's cache holds #14, and only focus
	// reads again within the hour.
	s.refreshEvery(t, 3600)
	s.github.fail()
	term = tuidrive.Start(t, program)
	term.WaitFor("could not read GitHub at github.com")
	term.WaitFor("Expire the widget cache")
	s.github.answer(nil)
	term.Type("\x1b[I")
	term.WaitFor("Count cache hits")
	term.WaitGone("Expire the widget cache")
	term.Press("q")
	if code := term.WaitExit(); code != 0 {
		t.Errorf("q exited %d", code)
	}

	// PRS_REPOS_REGISTRY names other repos, so nothing kept is theirs, and a read that fails
	// is not drawn as a registry with no open pull requests.
	other := filepath.Join(t.TempDir(), "repos.json")
	if err := os.WriteFile(other, []byte(`{"repos": [{"name": "other", "owner": "acme", "status": "active"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s.env["PRS_REPOS_REGISTRY"] = other
	s.github.fail()
	term = tuidrive.Start(t, program)
	term.WaitFor("No provider could be read")
	term.Press("q")
	term.WaitExit()
}

// The board's own model, opened on the stand-ins' pull requests once their reads land, keeps the
// keys every board shares.
func TestTheTUIMeetsTheFloor(t *testing.T) {
	s := newStandIn(t)
	for name, value := range s.env {
		t.Setenv(name, value)
	}
	b, cfg, err := loadBoard()
	if err != nil {
		t.Fatal(err)
	}
	window, err := pullrequests.ParseSince("2d", time.Local)
	if err != nil {
		t.Fatal(err)
	}
	b.ReadClosed(window, cfg.ClosedRefreshEvery)
	tabs, closers, err := openTabs(t.Context(), b, cfg, gotermstyle.NewPalette(false), "", nil)
	t.Cleanup(func() {
		for _, close := range closers {
			_ = close()
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	gotermboard.RefreshAll(t.Context(), b.Sources()...)
	tabs.Update(tea.WindowSizeMsg{Width: onceFallbackWidth, Height: onceFallbackHeight})
	settle(tabs, tabs.Init())
	floortest.Check(t, tabs, floortest.Has{Views: true, List: true})
}

// settle runs cmd and what the messages it yields start, a few rounds deep, feeding each message
// to model. A command still waiting after half a second is a clock or a watch, and is dropped.
func settle(model tea.Model, cmd tea.Cmd) {
	pending := []tea.Cmd{cmd}
	for range 4 {
		var msgs []tea.Msg
		for len(pending) > 0 {
			results := make(chan tea.Msg, len(pending))
			for _, c := range pending {
				if c == nil {
					results <- nil
					continue
				}
				go func() { results <- c() }()
			}
			waiting, deadline := len(pending), time.After(500*time.Millisecond)
			pending = nil
		collect:
			for range waiting {
				select {
				case msg := <-results:
					if batch, ok := msg.(tea.BatchMsg); ok {
						pending = append(pending, batch...)
					} else if msg != nil {
						msgs = append(msgs, msg)
					}
				case <-deadline:
					break collect
				}
			}
		}
		if len(msgs) == 0 {
			return
		}
		for _, msg := range msgs {
			_, next := model.Update(msg)
			pending = append(pending, next)
		}
	}
}
