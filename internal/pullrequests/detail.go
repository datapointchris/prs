package pullrequests

import (
	"context"
	"slices"
	"sync"
	"time"
)

// Detail is what a pull request's own read adds to its row: who reviewed it at which
// commit, its conversation, its files, its commits and its head's checks. Each list holds
// as many as its query asks for, and each count is the whole.
type Detail struct {
	// HeadOID, UpdatedAt and ChecksRollup are the pull request's as this read found them. A
	// listing whose row differs in any reads it again. A check finishing moves neither the
	// head nor the update time, so the rollup is what reads checks again once they finish.
	HeadOID        string    `json:"head_oid"`
	UpdatedAt      time.Time `json:"updated_at"`
	ChecksRollup   string    `json:"checks_rollup"`
	ReadAt         time.Time `json:"read_at"`
	ReviewRequests []string  `json:"review_requests"`
	Reviews        []Review  `json:"reviews"`
	ReviewCount    int       `json:"review_count"`
	Comments       []Comment `json:"comments"`
	CommentCount   int       `json:"comment_count"`
	Threads        []Thread  `json:"threads"`
	ThreadCount    int       `json:"thread_count"`
	Files          []File    `json:"files"`
	FileCount      int       `json:"file_count"`
	Commits        []Commit  `json:"commits"`
	CommitCount    int       `json:"commit_count"`
	Checks         []Check   `json:"checks"`
}

// Review is one submitted review, and the commit it was submitted against, which is what
// says how much changed since.
type Review struct {
	Author string `json:"author"`
	// AuthorType is the author's kind, such as User or Bot, and AuthorAssociation what the
	// author is to the repo, such as OWNER or NONE, in the provider's words. Both are empty
	// where the provider does not say.
	AuthorType        string `json:"author_type"`
	AuthorAssociation string `json:"author_association"`
	State             string `json:"state"`
	Body              string `json:"body"`
	// SubmittedAt is null for a review still pending, and CommitOID empty where the commit
	// is gone from the branch.
	SubmittedAt *time.Time `json:"submitted_at"`
	CommitOID   string     `json:"commit_oid"`
	URL         string     `json:"url"`
}

// NewestReview is the review submitted last, and false where none was. A pending review has
// no time yet, so it is not one.
func (d Detail) NewestReview() (Review, bool) {
	newest := -1
	for i, review := range d.Reviews {
		if review.SubmittedAt != nil && (newest < 0 || !review.SubmittedAt.Before(*d.Reviews[newest].SubmittedAt)) {
			newest = i
		}
	}
	if newest < 0 {
		return Review{}, false
	}
	return d.Reviews[newest], true
}

// SinceReview is how the head stands against the commit the newest review read.
type SinceReview struct {
	// Commits is how many commits came after the reviewed one, where Known.
	Commits int
	// Gone says the branch does not hold the reviewed commit, as after a rebase.
	Gone bool
	// Known is false where no review was submitted, or the reviewed commit is older than the
	// commits the read holds, so neither Commits nor Gone can be told.
	Known bool
}

// SinceReview is how many commits came after the one the newest review read, or that it is
// gone from the branch. The commits the read holds end at the head, so a reviewed commit
// missing from a whole list is not on the branch.
func (d Detail) SinceReview() SinceReview {
	review, ok := d.NewestReview()
	switch {
	case !ok:
		return SinceReview{}
	case review.CommitOID == "":
		return SinceReview{Gone: true, Known: true}
	case review.CommitOID == d.HeadOID:
		return SinceReview{Known: true}
	}
	for i, commit := range d.Commits {
		if commit.OID == review.CommitOID {
			return SinceReview{Commits: len(d.Commits) - 1 - i, Known: true}
		}
	}
	if d.CommitCount > len(d.Commits) {
		return SinceReview{}
	}
	return SinceReview{Gone: true, Known: true}
}

// Comment is one comment, on the conversation or in a review thread. AuthorType and
// AuthorAssociation are as on a Review.
type Comment struct {
	Author            string    `json:"author"`
	AuthorType        string    `json:"author_type"`
	AuthorAssociation string    `json:"author_association"`
	Body              string    `json:"body"`
	CreatedAt         time.Time `json:"created_at"`
	URL               string    `json:"url"`
}

// Thread is one review thread on a line of a file. Line is null where the thread's line is
// gone from the diff. Side is LEFT where Line counts in the base's copy of the file and RIGHT
// where it counts in the head's.
type Thread struct {
	Path         string    `json:"path"`
	Line         *int      `json:"line"`
	Side         string    `json:"side"`
	Resolved     bool      `json:"resolved"`
	Outdated     bool      `json:"outdated"`
	Comments     []Comment `json:"comments"`
	CommentCount int       `json:"comment_count"`
}

// File is one changed file. Change is the provider's word, such as MODIFIED or ADDED.
type File struct {
	Path      string `json:"path"`
	Additions int    `json:"additions"`
	Deletions int    `json:"deletions"`
	Change    string `json:"change"`
}

// Commit is one commit on the branch, newest last.
type Commit struct {
	OID         string    `json:"oid"`
	Headline    string    `json:"headline"`
	Author      string    `json:"author"`
	CommittedAt time.Time `json:"committed_at"`
}

// Check is one check run or commit status on the head commit. State is a run's conclusion
// once it has one and its status before, or a status's state.
type Check struct {
	Name  string `json:"name"`
	State string `json:"state"`
	URL   string `json:"url"`
}

// detailsAtOnce is how many pull requests' details are read at the same time.
const detailsAtOnce = 4

// Details holds each pull request's Detail in memory, by Key, read in the background
// after a listing lands, so moving the cursor never waits on the network. An entry is read
// again when its row's head commit, update time or checks rollup moves, or when its last
// read failed, so a pull request that reads cleanly and stays unchanged is asked for once.
type Details struct {
	mu      sync.Mutex
	entries map[string]*detailEntry
}

type detailEntry struct {
	provider string
	detail   Detail
	held     bool
	reading  bool
	fault    string
}

// DetailState is how one pull request's detail stands.
type DetailState struct {
	Detail Detail
	// Held says Detail was read. A read under way or failed keeps the last one held.
	Held    bool
	Reading bool
	// Fault is why the newest read failed, and empty where it read.
	Fault string
}

// NewDetails is an empty cache.
func NewDetails() *Details { return &Details{entries: map[string]*detailEntry{}} }

// Of is how the pull request's detail stands now.
func (d *Details) Of(pr PullRequest) DetailState {
	d.mu.Lock()
	defer d.mu.Unlock()
	entry, ok := d.entries[pr.Key()]
	if !ok {
		return DetailState{}
	}
	return DetailState{Detail: entry.detail, Held: entry.held, Reading: entry.reading, Fault: entry.fault}
}

// Prefetch reads, in the background and detailsAtOnce at a time, the detail of each of
// provider's pull requests in prs whose held detail is missing, failed or older than its
// row. prs is that provider's whole listing, so it also drops the detail of each of the
// provider's pull requests prs does not hold. It returns at once, and the channel closes
// when every read it started has ended.
//
// first is the key of the pull request to read ahead of the rest, such as the cursor's. It is
// asked as each read is about to start, so a cursor that moves while the reads run, or that
// lands on a row only after they began, still waits on no more than those under way.
func (d *Details) Prefetch(ctx context.Context, provider Provider, prs []PullRequest, first func() string) <-chan struct{} {
	done := make(chan struct{})
	if provider.Detail == nil {
		close(done)
		return done
	}
	due := d.claim(provider.Name, prs)
	go func() {
		defer close(done)
		slots := make(chan struct{}, detailsAtOnce)
		var wg sync.WaitGroup
		for len(due) > 0 {
			slots <- struct{}{}
			key := first()
			at := max(slices.IndexFunc(due, func(pr PullRequest) bool { return pr.Key() == key }), 0)
			pr := due[at]
			due = slices.Delete(due, at, at+1)
			wg.Go(func() {
				defer func() { <-slots }()
				detail, err := provider.Detail(ctx, pr)
				d.store(pr, detail, err)
			})
		}
		wg.Wait()
	}()
	return done
}

// claim marks each pull request whose detail is due as reading, and drops the entry of
// each of the provider's pull requests prs does not hold.
func (d *Details) claim(provider string, prs []PullRequest) []PullRequest {
	d.mu.Lock()
	defer d.mu.Unlock()
	listed := make(map[string]bool, len(prs))
	var due []PullRequest
	for _, pr := range prs {
		listed[pr.Key()] = true
		entry, ok := d.entries[pr.Key()]
		if !ok {
			entry = &detailEntry{provider: provider}
			d.entries[pr.Key()] = entry
		}
		if entry.reading || (entry.held && entry.fault == "" && current(entry.detail, pr)) {
			continue
		}
		entry.reading = true
		due = append(due, pr)
	}
	for key, entry := range d.entries {
		if entry.provider == provider && !listed[key] && !entry.reading {
			delete(d.entries, key)
		}
	}
	return due
}

// current says the detail was read at the row's head commit, update time and checks rollup.
func current(detail Detail, pr PullRequest) bool {
	return pr.HeadOID != nil && pr.UpdatedAt != nil &&
		detail.HeadOID == *pr.HeadOID && detail.UpdatedAt.Equal(*pr.UpdatedAt) && detail.ChecksRollup == pr.Checks
}

func (d *Details) store(pr PullRequest, detail Detail, err error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	// claim keeps an entry while it is reading, so the one this read claimed is still there.
	entry := d.entries[pr.Key()]
	entry.reading = false
	if err != nil {
		entry.fault = err.Error()
		return
	}
	entry.detail, entry.held, entry.fault = detail, true, ""
}
