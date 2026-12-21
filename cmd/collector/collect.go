package main

import (
	"context"
	"sort"
	"time"
)

// Age buckets in days: <30, 30-90, 91-365, >365.
var bucketNames = []string{"under_30", "30_90", "91_365", "over_365"}

type Stats struct {
	Count     int            `json:"count"`
	MedianAge *float64       `json:"median_age_days"` // null when there are none
	OldestAge *float64       `json:"oldest_age_days"`
	Buckets   map[string]int `json:"buckets"`
}

type Release struct {
	Tag         string    `json:"tag"`
	PublishedAt time.Time `json:"published_at"`
	AgeDays     float64   `json:"age_days"`
}

type RepoResult struct {
	Owner            string         `json:"owner"`
	Name             string         `json:"name"`
	Mine             bool           `json:"mine"`
	DefaultBranch    string         `json:"default_branch,omitempty"`
	PRs              *Stats         `json:"prs,omitempty"`         // human, non-draft
	DraftPRs         *Stats         `json:"draft_prs,omitempty"`   // human drafts
	BotPRs           *Stats         `json:"bot_prs,omitempty"`     // bot PRs, drafts included
	BotAuthors       map[string]int `json:"bot_authors,omitempty"` // bot login -> open PR count
	Issues           *Stats         `json:"issues,omitempty"`
	Triage           *Triage        `json:"triage,omitempty"` // PR sections; refined by Queue when present
	Queue            []QueueItem    `json:"queue,omitempty"`  // ranked open PRs, only for repos you maintain
	QueueNote        string         `json:"queue_note,omitempty"`
	IssueQueue       []IssueItem    `json:"issue_queue,omitempty"` // ranked open issues, same repos
	IssueQueueNote   string         `json:"issue_queue_note,omitempty"`
	LastRelease      *Release       `json:"last_release"` // null: none, or unknown
	Unreleased       *Unreleased    `json:"unreleased"`   // null: unknown, see UnreleasedNote
	UnreleasedNote   string         `json:"unreleased_note,omitempty"`
	Dependencies     *Dependencies  `json:"dependencies"` // null: unknown, see DependenciesNote
	DependenciesNote string         `json:"dependencies_note,omitempty"`
	Error            string         `json:"error,omitempty"`
	StaleSince       *time.Time     `json:"stale_since,omitempty"` // set with Error: when the kept data was collected

	prs []item // slim open PRs, kept for the queue step
}

type item struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"createdAt"`
	IsDraft   bool      `json:"isDraft"`
	Author    *struct {
		Login    string `json:"login"`
		Typename string `json:"__typename"`
	} `json:"author"`

	// Slim PR fields, used by triage. Absent for issues.
	UpdatedAt      time.Time `json:"updatedAt"`
	Mergeable      string    `json:"mergeable"`
	ReviewDecision string    `json:"reviewDecision"`
	Additions      int       `json:"additions"`
	Deletions      int       `json:"deletions"`
	Commits        *struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct{ State string } `json:"statusCheckRollup"`
				CheckSuites       struct {
					Nodes []struct {
						Conclusion string `json:"conclusion"`
					} `json:"nodes"`
				} `json:"checkSuites"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
}

type connection struct {
	TotalCount int    `json:"totalCount"`
	Nodes      []item `json:"nodes"`
	PageInfo   struct {
		HasNextPage bool   `json:"hasNextPage"`
		EndCursor   string `json:"endCursor"`
	} `json:"pageInfo"`
}

const repoQuery = `
query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    defaultBranchRef { name }
    latestRelease { tagName publishedAt }
  }
}`

const prQuery = `
query($owner: String!, $name: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(states: OPEN, first: 100, after: $after) {
      totalCount
      pageInfo { hasNextPage endCursor }
      nodes {
        number title url createdAt updatedAt isDraft mergeable reviewDecision additions deletions
        author { login __typename }
        commits(last: 1) {
          nodes { commit { statusCheckRollup { state } checkSuites(first: 10) { nodes { conclusion } } } }
        }
      }
    }
  }
}`

const issueQuery = `
query($owner: String!, $name: String!, $after: String) {
  repository(owner: $owner, name: $name) {
    issues(states: OPEN, first: 100, after: $after) {
      totalCount
      pageInfo { hasNextPage endCursor }
      nodes { number createdAt author { login __typename } }
    }
  }
}`

func collectRepo(ctx context.Context, c *ghClient, owner, name string, now time.Time) (RepoResult, error) {
	res := RepoResult{Owner: owner, Name: name}
	vars := map[string]any{"owner": owner, "name": name}

	var meta struct {
		Repository struct {
			DefaultBranchRef *struct{ Name string }
			LatestRelease    *struct {
				TagName     string    `json:"tagName"`
				PublishedAt time.Time `json:"publishedAt"`
			}
		}
	}
	if err := c.query(ctx, repoQuery, vars, &meta); err != nil {
		return res, err
	}
	if b := meta.Repository.DefaultBranchRef; b != nil {
		res.DefaultBranch = b.Name
	}
	if r := meta.Repository.LatestRelease; r != nil {
		res.LastRelease = &Release{Tag: r.TagName, PublishedAt: r.PublishedAt, AgeDays: days(now.Sub(r.PublishedAt))}
	}

	prs, err := fetchPRs(ctx, c, vars)
	if err != nil {
		return res, err
	}
	issues, err := fetchAll(ctx, c, issueQuery, vars, func(d []byte) (connection, error) {
		var v struct{ Repository struct{ Issues connection } }
		err := jsonUnmarshal(d, &v)
		return v.Repository.Issues, err
	})
	if err != nil {
		return res, err
	}

	var human, draft, bot []time.Time
	for _, p := range prs {
		switch {
		case isBot(p):
			bot = append(bot, p.CreatedAt)
			if res.BotAuthors == nil {
				res.BotAuthors = map[string]int{}
			}
			res.BotAuthors[p.Author.Login]++
		case p.IsDraft:
			draft = append(draft, p.CreatedAt)
		default:
			human = append(human, p.CreatedAt)
		}
	}
	var iss []time.Time
	for _, i := range issues {
		iss = append(iss, i.CreatedAt)
	}
	res.PRs = stats(human, now)
	res.DraftPRs = stats(draft, now)
	res.BotPRs = stats(bot, now)
	res.Issues = stats(iss, now)
	res.Triage = triagePRs(prs)
	res.prs = prs

	// A failure here only loses the bot-merge date, not the whole repo.
	if merged, err := fetchMergedPRs(ctx, c, owner, name); err == nil {
		if t := lastBotMerge(merged); t != nil {
			age := round1(now.Sub(*t).Hours() / 24)
			res.Dependencies = &Dependencies{BotMergedAt: t, BotMergedAgeDay: &age}
		}
	}
	return res, nil
}

// fetchPRs lists open PRs. GitHub works out mergeability lazily and answers
// UNKNOWN until it has, so ask again while any are unknown.
func fetchPRs(ctx context.Context, c *ghClient, vars map[string]any) ([]item, error) {
	for attempt := 1; ; attempt++ {
		prs, err := fetchAll(ctx, c, prQuery, vars, func(d []byte) (connection, error) {
			var v struct {
				Repository struct{ PullRequests connection }
			}
			err := jsonUnmarshal(d, &v)
			return v.Repository.PullRequests, err
		})
		if err != nil || attempt == 3 || !anyUnknownMergeable(prs) {
			return prs, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Duration(attempt) * c.wait):
		}
	}
}

func anyUnknownMergeable(prs []item) bool {
	for _, p := range prs {
		if p.Mergeable == "UNKNOWN" {
			return true
		}
	}
	return false
}

func isBot(i item) bool {
	return i.Author != nil && i.Author.Typename == "Bot"
}

func days(d time.Duration) float64 {
	return float64(int(d.Hours()/24*10)) / 10
}

func stats(created []time.Time, now time.Time) *Stats {
	s := &Stats{Count: len(created), Buckets: map[string]int{}}
	for _, n := range bucketNames {
		s.Buckets[n] = 0
	}
	if len(created) == 0 {
		return s
	}
	ages := make([]float64, len(created))
	for i, t := range created {
		a := now.Sub(t).Hours() / 24
		ages[i] = a
		switch whole := int(a); { // buckets are whole days
		case whole < 30:
			s.Buckets["under_30"]++
		case whole <= 90:
			s.Buckets["30_90"]++
		case whole <= 365:
			s.Buckets["91_365"]++
		default:
			s.Buckets["over_365"]++
		}
	}
	sort.Float64s(ages)
	med := ages[len(ages)/2]
	if len(ages)%2 == 0 {
		med = (ages[len(ages)/2-1] + ages[len(ages)/2]) / 2
	}
	oldest := ages[len(ages)-1]
	med, oldest = round1(med), round1(oldest)
	s.MedianAge, s.OldestAge = &med, &oldest
	return s
}

func round1(f float64) float64 { return float64(int(f*10+0.5)) / 10 }
