package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"
)

// Issue triage, for repos you maintain. It uses only fields the issue list
// returns, so it costs a few queries per repo and needs no cache.

const (
	IssueResponse = "response" // recent, no maintainer has replied
	IssueActive   = "active"   // a maintainer replied, activity is recent
	IssuePR       = "pr"       // an open PR is linked to close it
	IssueStale    = "stale"    // no human activity for staleDays
)

var issueSectionOrder = []string{IssueResponse, IssueActive, IssuePR, IssueStale}

const (
	staleDays     = 90
	commentWindow = 50 // comments read per issue
)

// IssueItem is one open issue in a maintainer's work queue.
type IssueItem struct {
	Number       int       `json:"number"`
	Title        string    `json:"title"`
	URL          string    `json:"url"`
	Author       string    `json:"author"`
	Section      string    `json:"section"`
	Labels       []string  `json:"labels,omitempty"`
	Reactions    int       `json:"reactions"`
	Comments     int       `json:"comments"`
	LastActivity time.Time `json:"last_activity"` // last human comment, or creation
	LinkedPRs    []int     `json:"linked_prs,omitempty"`
	Notes        []string  `json:"notes,omitempty"`
}

type issueNode struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"createdAt"`
	Author    *login    `json:"author"`
	Reactions struct {
		TotalCount int `json:"totalCount"`
	} `json:"reactions"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	Comments struct {
		TotalCount int `json:"totalCount"`
		Nodes      []struct {
			CreatedAt time.Time `json:"createdAt"`
			Author    *struct {
				Login    string `json:"login"`
				Typename string `json:"__typename"`
			} `json:"author"`
		} `json:"nodes"`
	} `json:"comments"`
	ClosedBy struct {
		Nodes []struct {
			Number int    `json:"number"`
			State  string `json:"state"`
		} `json:"nodes"`
	} `json:"closedByPullRequestsReferences"`
}

const issueQueueQuery = `
query($owner: String!, $name: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    issues(states: OPEN, first: 50, after: $after) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number title url createdAt
        author { login }
        reactions { totalCount }
        labels(first: 10) { nodes { name } }
        comments(last: 50) { totalCount nodes { createdAt author { login __typename } } }
        closedByPullRequestsReferences(first: 5) { nodes { number state } }
      }
    }
  }
}`

func classifyIssue(n issueNode, maintainers map[string]bool, now time.Time) IssueItem {
	it := IssueItem{
		Number: n.Number, Title: n.Title, URL: n.URL, Reactions: n.Reactions.TotalCount,
		Comments: n.Comments.TotalCount, LastActivity: n.CreatedAt,
	}
	if n.Author != nil {
		it.Author = n.Author.Login
	}
	for _, l := range n.Labels.Nodes {
		it.Labels = append(it.Labels, l.Name)
	}
	for _, p := range n.ClosedBy.Nodes {
		if p.State == "OPEN" {
			it.LinkedPRs = append(it.LinkedPRs, p.Number)
		}
	}

	// Comments older than the window are unseen; don't claim nobody replied.
	answered := maintainers[strings.ToLower(it.Author)] || n.Comments.TotalCount > len(n.Comments.Nodes)
	lastIsMaintainer := maintainers[strings.ToLower(it.Author)]
	for _, c := range n.Comments.Nodes { // oldest first
		if c.Author != nil && c.Author.Typename == "Bot" {
			continue
		}
		who := ""
		if c.Author != nil {
			who = strings.ToLower(c.Author.Login)
		}
		lastIsMaintainer = maintainers[who]
		answered = answered || lastIsMaintainer
		if c.CreatedAt.After(it.LastActivity) {
			it.LastActivity = c.CreatedAt
		}
	}

	quiet := now.Sub(it.LastActivity) >= staleDays*24*time.Hour
	switch {
	case len(it.LinkedPRs) > 0:
		it.Section = IssuePR
	case quiet:
		it.Section = IssueStale
		if !answered {
			it.Notes = append(it.Notes, "never answered")
		}
	case !answered:
		it.Section = IssueResponse
	default:
		it.Section = IssueActive
		if !lastIsMaintainer {
			it.Notes = append(it.Notes, "waiting on maintainer")
		}
	}
	return it
}

// sortIssues orders by section. Stale issues go longest-quiet first (close
// candidates); the others put ones waiting on a maintainer first, then the most
// reactions, then the most recent activity.
func sortIssues(l []IssueItem) {
	rank := map[string]int{}
	for i, s := range issueSectionOrder {
		rank[s] = i
	}
	waiting := func(i IssueItem) bool {
		for _, n := range i.Notes {
			if n == "waiting on maintainer" {
				return true
			}
		}
		return false
	}
	sort.SliceStable(l, func(i, j int) bool {
		a, b := l[i], l[j]
		if a.Section != b.Section {
			return rank[a.Section] < rank[b.Section]
		}
		if a.Section == IssueStale {
			return a.LastActivity.Before(b.LastActivity)
		}
		if wa, wb := waiting(a), waiting(b); wa != wb {
			return wa
		}
		if a.Reactions != b.Reactions {
			return a.Reactions > b.Reactions
		}
		return a.LastActivity.After(b.LastActivity)
	})
}

// addIssueQueue fills res.IssueQueue. A failure leaves it unknown with a note.
func addIssueQueue(ctx context.Context, c *ghClient, res *RepoResult, maintainers map[string]bool, now time.Time) {
	var out []IssueItem
	var after any
	for {
		if c.lowOnPoints() {
			res.IssueQueueNote = "not fetched: rate limit"
			return
		}
		var r struct {
			Repository struct {
				Issues struct {
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
					Nodes []issueNode `json:"nodes"`
				} `json:"issues"`
			} `json:"repository"`
		}
		v := map[string]any{"owner": res.Owner, "name": res.Name, "after": after}
		if err := c.query(ctx, issueQueueQuery, v, &r); err != nil {
			res.IssueQueueNote = err.Error()
			return
		}
		for _, n := range r.Repository.Issues.Nodes {
			out = append(out, classifyIssue(n, maintainers, now))
		}
		p := r.Repository.Issues.PageInfo
		if !p.HasNextPage {
			break
		}
		after = p.EndCursor
	}
	sortIssues(out)
	res.IssueQueue = out
	fmt.Fprintf(os.Stderr, "%s/%s: issue queue %d issues\n", res.Owner, res.Name, len(out))
}
