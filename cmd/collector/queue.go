package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Tier 2: for repos you maintain, read each PR's comments, reviews and
// commits to work out who the PR is waiting on. Those history-derived facts
// are cached per PR and only re-fetched when GitHub's updatedAt changes. CI,
// mergeable state and review decision come fresh from tier 1 every night.

// minRemaining is the GraphQL points left below which no more history is fetched.
const minRemaining = 200

// QueueItem is one open PR in a maintainer's work queue.
type QueueItem struct {
	Number    int        `json:"number"`
	Title     string     `json:"title"`
	URL       string     `json:"url"`
	Author    string     `json:"author"`
	Section   string     `json:"section"`
	CI        string     `json:"ci"` // pass, fail, pending, held or none
	Additions int        `json:"additions"`
	Deletions int        `json:"deletions"`
	Since     *time.Time `json:"since,omitempty"` // start of the current wait
	Notes     []string   `json:"notes,omitempty"`
}

// PRFacts is what the history says about a PR; it only changes when the PR is updated.
type PRFacts struct {
	UpdatedAt       time.Time  `json:"updated_at"`
	LastMaintainer  *time.Time `json:"last_maintainer,omitempty"`
	WaitingSince    *time.Time `json:"waiting_since,omitempty"` // nil: the author owes a response
	CurrentApproval bool       `json:"current_approval"`
	Unsigned        bool       `json:"unsigned"`
	Unresolved      int        `json:"unresolved"`
	FirstTimer      bool       `json:"first_timer"`
}

type repoCache struct {
	Maintainers string          `json:"maintainers"` // key of the set the facts were computed with
	PRs         map[int]PRFacts `json:"prs"`
}

type triageCache struct {
	Repos map[string]*repoCache `json:"repos"`
}

func loadTriageCache(path string) *triageCache {
	c := &triageCache{Repos: map[string]*repoCache{}}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, c)
	}
	if c.Repos == nil {
		c.Repos = map[string]*repoCache{}
	}
	return c
}

// save writes the cache. Repos not collected this run keep their entry only if
// they were collected (so dropped repos disappear); failed repos keep the old one.
func (c *triageCache) save(path string, repos []RepoResult) error {
	keep := map[string]*repoCache{}
	for _, r := range repos {
		k := strings.ToLower(r.Owner + "/" + r.Name)
		if rc := c.Repos[k]; rc != nil {
			keep[k] = rc
		}
	}
	b, err := json.MarshalIndent(triageCache{Repos: keep}, "", " ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o644)
}

// ---- GitHub data ----

type login struct {
	Login string `json:"login"`
}

type fullPR struct {
	AuthorAssociation string `json:"authorAssociation"`
	ReviewRequests    struct {
		Nodes []struct {
			RequestedReviewer *login `json:"requestedReviewer"`
		} `json:"nodes"`
	} `json:"reviewRequests"`
	Comments struct {
		Nodes []struct {
			Author    *login    `json:"author"`
			CreatedAt time.Time `json:"createdAt"`
		} `json:"nodes"`
	} `json:"comments"`
	Reviews struct {
		Nodes []struct {
			Author      *login    `json:"author"`
			State       string    `json:"state"`
			SubmittedAt time.Time `json:"submittedAt"`
			Commit      *struct {
				Oid string `json:"oid"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"reviews"`
	ReviewThreads struct {
		Nodes []struct {
			IsResolved bool `json:"isResolved"`
			First      struct {
				Nodes []struct {
					Author *login `json:"author"`
				} `json:"nodes"`
			} `json:"first"`
			Comments struct {
				Nodes []struct {
					Author    *login    `json:"author"`
					CreatedAt time.Time `json:"createdAt"`
					State     string    `json:"state"`
				} `json:"nodes"`
			} `json:"comments"`
		} `json:"nodes"`
	} `json:"reviewThreads"`
	Commits struct {
		Nodes []struct {
			Commit struct {
				Oid           string    `json:"oid"`
				Message       string    `json:"message"`
				CommittedDate time.Time `json:"committedDate"`
				Parents       struct {
					TotalCount int `json:"totalCount"`
				} `json:"parents"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

const historyQuery = `
query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      authorAssociation
      reviewRequests(first: 20) { nodes { requestedReviewer { ... on User { login } } } }
      comments(last: 50) { nodes { author { login } createdAt } }
      reviews(last: 50) { nodes { author { login } state submittedAt commit { oid } } }
      reviewThreads(last: 50) {
        nodes {
          isResolved
          first: comments(first: 1) { nodes { author { login } } }
          comments(last: 10) { nodes { author { login } createdAt state } }
        }
      }
      commits(last: 100) { nodes { commit { oid message committedDate parents { totalCount } } } }
    }
  }
}`

const maintainersQuery = `
query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    object(expression: "HEAD:MAINTAINERS.md") { ... on Blob { text } }
  }
}`

var maintainerRE = regexp.MustCompile(`(?:^|[^\w.])@([\w-]+)`)

// parseMaintainers returns the lower-cased handles mentioned in MAINTAINERS.md.
// Handles glued to a word or dot (email addresses) are skipped.
func parseMaintainers(text string) map[string]bool {
	out := map[string]bool{}
	for _, m := range maintainerRE.FindAllStringSubmatch(text, -1) {
		out[strings.ToLower(m[1])] = true
	}
	return out
}

func maintainerKey(m map[string]bool) string {
	var l []string
	for k := range m {
		l = append(l, k)
	}
	sort.Strings(l)
	return strings.Join(l, ",")
}

func loginOf(l *login) string {
	if l == nil || l.Login == "" {
		return "ghost" // deleted account
	}
	return strings.ToLower(l.Login)
}

// ---- Facts ----

type event struct {
	at  time.Time
	who string
}

// computeFacts works out the history-derived facts for one PR. createdAt starts
// the wait when no maintainer has responded yet.
func computeFacts(slim item, h fullPR, maintainers map[string]bool) PRFacts {
	author := "ghost"
	if slim.Author != nil && slim.Author.Login != "" {
		author = strings.ToLower(slim.Author.Login)
	}
	f := PRFacts{UpdatedAt: slim.UpdatedAt}
	f.FirstTimer = h.AuthorAssociation == "FIRST_TIMER" || h.AuthorAssociation == "FIRST_TIME_CONTRIBUTOR"

	var events []event
	for _, c := range h.Comments.Nodes {
		events = append(events, event{c.CreatedAt, loginOf(c.Author)})
	}
	for _, r := range h.Reviews.Nodes {
		if r.State != "PENDING" {
			events = append(events, event{r.SubmittedAt, loginOf(r.Author)})
		}
	}
	for _, t := range h.ReviewThreads.Nodes {
		for _, c := range t.Comments.Nodes {
			if c.State != "PENDING" {
				events = append(events, event{c.CreatedAt, loginOf(c.Author)})
			}
		}
		// Threads someone else opened that are still open. Replies or a ping
		// do not resolve them.
		if !t.IsResolved && len(t.First.Nodes) > 0 && loginOf(t.First.Nodes[0].Author) != author {
			f.Unresolved++
		}
	}

	var lastMaint *time.Time
	var authorTimes []time.Time
	for _, e := range events {
		if e.who == author {
			authorTimes = append(authorTimes, e.at)
		} else if maintainers[e.who] {
			if lastMaint == nil || e.at.After(*lastMaint) {
				t := e.at
				lastMaint = &t
			}
		}
	}
	for _, n := range h.Commits.Nodes {
		authorTimes = append(authorTimes, n.Commit.CommittedDate)
		// Merge commits made by the "Update branch" button are not signed off.
		if n.Commit.Parents.TotalCount < 2 && !strings.Contains(n.Commit.Message, "Signed-off-by:") {
			f.Unsigned = true
		}
	}
	f.LastMaintainer = lastMaint
	if lastMaint == nil {
		t := slim.CreatedAt
		f.WaitingSince = &t
	} else {
		// The wait starts at the author's first action after the last maintainer one.
		for _, t := range authorTimes {
			if t.After(*lastMaint) && (f.WaitingSince == nil || t.Before(*f.WaitingSince)) {
				t := t
				f.WaitingSince = &t
			}
		}
	}
	f.CurrentApproval = hasCurrentApproval(slim, h, maintainers)
	return f
}

// hasCurrentApproval reports whether a maintainer's approval still covers the
// PR. GitHub keeps reporting a PR as approved after new commits or a
// re-requested review, so reviewDecision alone is not enough.
func hasCurrentApproval(slim item, h fullPR, maintainers map[string]bool) bool {
	if slim.ReviewDecision != "APPROVED" {
		return false
	}
	requested := map[string]bool{}
	for _, r := range h.ReviewRequests.Nodes {
		if r.RequestedReviewer != nil {
			requested[strings.ToLower(r.RequestedReviewer.Login)] = true
		}
	}
	// The head commit, plus those behind it that only merge commits follow.
	covered := map[string]bool{}
	for i := len(h.Commits.Nodes) - 1; i >= 0; i-- {
		c := h.Commits.Nodes[i].Commit
		covered[c.Oid] = true
		if c.Parents.TotalCount < 2 {
			break
		}
	}
	type rev struct {
		state, oid string
	}
	latest := map[string]rev{}
	for _, r := range h.Reviews.Nodes {
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			oid := ""
			if r.Commit != nil {
				oid = r.Commit.Oid
			}
			latest[loginOf(r.Author)] = rev{r.State, oid}
		}
	}
	for who, r := range latest {
		if r.state == "APPROVED" && maintainers[who] && !requested[who] && covered[r.oid] {
			return true
		}
	}
	return false
}

// ---- Classification ----

// sectionOrder is the order the queue is shown in.
var sectionOrder = []string{SecMerge, SecQuick, SecReview, SecApprove, SecBot, SecCI, SecRebase, SecAuthor, SecDraft}

func ciLabel(p item) string {
	if p.heldForApproval() {
		return "held"
	}
	switch p.ciState() {
	case "SUCCESS":
		return "pass"
	case "":
		return "none"
	case "PENDING":
		return "pending"
	}
	return "fail"
}

// classifyFull combines tier-1 fields with the cached history facts.
func classifyFull(p item, f PRFacts) QueueItem {
	approved := f.CurrentApproval
	changesRequested := p.ReviewDecision == "CHANGES_REQUESTED"
	ciOK := p.ciState() == "SUCCESS"

	var section string
	switch {
	case p.IsDraft:
		section = SecDraft
	case isBot(p):
		section = SecBot
	case p.Mergeable == "CONFLICTING":
		section = SecRebase
	case p.heldForApproval():
		section = SecApprove
	case approved && ciOK:
		section = SecMerge
	case f.WaitingSince == nil:
		section = SecAuthor
	case !ciOK:
		section = SecCI
	case changesRequested && f.LastMaintainer == nil:
		section = SecAuthor
	case !f.Unsigned && f.Unresolved == 0 && p.Additions+p.Deletions <= QuickWinLines:
		section = SecQuick
	default:
		section = SecReview
	}

	var notes []string
	if approved {
		notes = append(notes, "approved")
	} else if p.ReviewDecision == "APPROVED" {
		notes = append(notes, "approval outdated")
	}
	if changesRequested {
		notes = append(notes, "changes requested")
	}
	if f.LastMaintainer != nil && f.WaitingSince != nil {
		notes = append(notes, "updated since review")
	} else if f.LastMaintainer == nil {
		notes = append(notes, "no maintainer response")
	}
	if f.FirstTimer {
		notes = append(notes, "first-time contributor")
	}
	if f.Unsigned && !isBot(p) {
		notes = append(notes, "missing DCO")
	}
	if f.Unresolved > 0 {
		s := ""
		if f.Unresolved != 1 {
			s = "s"
		}
		notes = append(notes, fmt.Sprintf("%d unresolved thread%s", f.Unresolved, s))
	}
	switch p.Mergeable {
	case "CONFLICTING":
		notes = append(notes, "conflicts")
	case "UNKNOWN":
		notes = append(notes, "conflicts not checked yet")
	}

	// For PRs waiting on the author, count from the last maintainer action.
	since := f.WaitingSince
	if since == nil {
		since = f.LastMaintainer
	}
	return newQueueItem(p, section, since, notes)
}

func newQueueItem(p item, section string, since *time.Time, notes []string) QueueItem {
	q := QueueItem{
		Number: p.Number, Title: p.Title, URL: p.URL, Section: section, CI: ciLabel(p),
		Additions: p.Additions, Deletions: p.Deletions, Since: since, Notes: notes,
	}
	if p.Author != nil {
		q.Author = p.Author.Login
	}
	return q
}

// ---- Orchestration ----

// fetchMaintainers returns the handles in MAINTAINERS.md plus extra.
func fetchMaintainers(ctx context.Context, c *ghClient, res *RepoResult, extra []string) (map[string]bool, error) {
	vars := map[string]any{"owner": res.Owner, "name": res.Name}

	var m struct {
		Repository struct {
			Object *struct{ Text string } `json:"object"`
		} `json:"repository"`
	}
	if err := c.query(ctx, maintainersQuery, vars, &m); err != nil {
		return nil, fmt.Errorf("MAINTAINERS.md: %w", err)
	}
	maintainers := map[string]bool{}
	if m.Repository.Object != nil {
		maintainers = parseMaintainers(m.Repository.Object.Text)
	}
	for _, r := range extra {
		maintainers[strings.ToLower(r)] = true
	}
	if len(maintainers) == 0 {
		return nil, fmt.Errorf("no maintainers found in MAINTAINERS.md")
	}
	return maintainers, nil
}

// addQueue fills res.Queue for a repo you maintain. PRs whose history can't be
// read fall back to the tier-1 classification; they never fail the repo.
func addQueue(ctx context.Context, c *ghClient, res *RepoResult, cache *triageCache, maintainers map[string]bool) {
	full := res.Owner + "/" + res.Name
	key := strings.ToLower(full)
	old := cache.Repos[key]
	rc := &repoCache{Maintainers: maintainerKey(maintainers), PRs: map[int]PRFacts{}}
	if old != nil && old.Maintainers == rc.Maintainers {
		// Only open PRs are carried over, so closed ones drop out of the cache.
		for _, p := range res.prs {
			if f, ok := old.PRs[p.Number]; ok {
				rc.PRs[p.Number] = f
			}
		}
	}

	var fetched, reused, failed, skipped int
	var queue []QueueItem
	for _, p := range res.prs {
		if p.IsDraft || isBot(p) { // never need history
			queue = append(queue, classifyFull(p, PRFacts{UpdatedAt: p.UpdatedAt}))
			continue
		}
		if f, ok := rc.PRs[p.Number]; ok && f.UpdatedAt.Equal(p.UpdatedAt) {
			reused++
			queue = append(queue, classifyFull(p, f))
			continue
		}
		delete(rc.PRs, p.Number)
		if c.lowOnPoints() {
			skipped++
			queue = append(queue, fallbackItem(p, "history not fetched: rate limit"))
			continue
		}
		var r struct {
			Repository struct {
				PullRequest *fullPR `json:"pullRequest"`
			} `json:"repository"`
		}
		v := map[string]any{"owner": res.Owner, "name": res.Name, "number": p.Number}
		if err := c.query(ctx, historyQuery, v, &r); err != nil || r.Repository.PullRequest == nil {
			failed++
			queue = append(queue, fallbackItem(p, "history unavailable"))
			continue
		}
		f := computeFacts(p, *r.Repository.PullRequest, maintainers)
		rc.PRs[p.Number] = f
		fetched++
		queue = append(queue, classifyFull(p, f))
	}
	cache.Repos[key] = rc

	sortQueue(queue)
	res.Queue = queue
	res.Triage = triageFromQueue(queue)
	fmt.Fprintf(os.Stderr, "%s: queue %d PRs (%d fetched, %d cached, %d failed, %d skipped)\n",
		full, len(queue), fetched, reused, failed, skipped)
}

// fallbackItem classifies from tier-1 fields alone and says so.
func fallbackItem(p item, note string) QueueItem {
	t := p.CreatedAt
	return newQueueItem(p, classifyPR(p), &t, []string{note})
}

func sortQueue(q []QueueItem) {
	rank := map[string]int{}
	for i, s := range sectionOrder {
		rank[s] = i
	}
	sort.SliceStable(q, func(i, j int) bool {
		a, b := q[i], q[j]
		if rank[a.Section] != rank[b.Section] {
			return rank[a.Section] < rank[b.Section]
		}
		if a.Since != nil && b.Since != nil && !a.Since.Equal(*b.Since) {
			return a.Since.Before(*b.Since)
		}
		return a.Number < b.Number
	})
}

func triageFromQueue(q []QueueItem) *Triage {
	t := &Triage{Sections: map[string]int{}}
	for _, s := range sectionOrder {
		t.Sections[s] = 0
	}
	for _, i := range q {
		t.Sections[i.Section]++
		switch i.Section {
		case SecMerge, SecQuick, SecReview, SecApprove:
			t.Actionable++
		}
	}
	return t
}
