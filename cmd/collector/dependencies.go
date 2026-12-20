package main

import (
	"context"
	"strings"
	"time"
)

// Dependencies describes how recently a repo's dependencies were touched.
// Open bot PRs (the "pending" half of the metric) are already in RepoResult.BotPRs.
type Dependencies struct {
	GoModChangedAt  *time.Time `json:"go_mod_changed_at"` // last default-branch commit touching go.mod
	GoModAgeDays    *float64   `json:"go_mod_age_days"`
	GoModChangeBot  bool       `json:"go_mod_change_by_bot"`
	BotMergedAt     *time.Time `json:"bot_pr_merged_at"` // last merged Dependabot/Renovate PR
	BotMergedAgeDay *float64   `json:"bot_pr_merged_age_days"`
}

// computeGoModChange reports the committer date of the newest default-branch
// commit that changed go.mod. It returns nil and a note when there is none
// (not a Go module, or go.mod never existed on the branch).
func computeGoModChange(ctx context.Context, dir, branch string, now time.Time) (*Dependencies, string, error) {
	out, err := git(ctx, dir, "log", "-1", "--format=%cI%x09%an%x09%ae", "refs/heads/"+branch, "--", "go.mod")
	if err != nil {
		return nil, "", err
	}
	line := strings.TrimSpace(out)
	if line == "" {
		return nil, "no commits touch go.mod", nil
	}
	f := strings.Split(line, "\t")
	if len(f) != 3 {
		return nil, "", errUnexpectedLog(line)
	}
	when, err := time.Parse(time.RFC3339, f[0])
	if err != nil {
		return nil, "", err
	}
	when = when.UTC()
	age := round1(now.Sub(when).Hours() / 24)
	return &Dependencies{GoModChangedAt: &when, GoModAgeDays: &age, GoModChangeBot: isBotCommit(f[1], f[2])}, "", nil
}

// isDependencyBot matches the dependency-update bots named in the plan.
func isDependencyBot(login string) bool {
	l := strings.ToLower(login)
	return strings.Contains(l, "dependabot") || strings.Contains(l, "renovate")
}

// lastBotMerge returns the newest merge time among Dependabot/Renovate PRs,
// or nil when none are in the list.
func lastBotMerge(prs []mergedPR) *time.Time {
	var best *time.Time
	for _, p := range prs {
		if p.Author == nil || !isDependencyBot(p.Author.Login) || p.MergedAt == nil {
			continue
		}
		if best == nil || p.MergedAt.After(*best) {
			t := *p.MergedAt
			best = &t
		}
	}
	return best
}

type mergedPR struct {
	MergedAt *time.Time `json:"mergedAt"`
	Author   *struct {
		Login string `json:"login"`
	} `json:"author"`
}

// Most recently updated merged PRs; a bot merge older than the newest 100
// updates is reported as unknown rather than guessed.
const mergedPRQuery = `
query($owner: String!, $name: String!) {
  repository(owner: $owner, name: $name) {
    pullRequests(states: MERGED, first: 100, orderBy: {field: UPDATED_AT, direction: DESC}) {
      nodes { mergedAt author { login } }
    }
  }
}`

func fetchMergedPRs(ctx context.Context, c *ghClient, owner, name string) ([]mergedPR, error) {
	var v struct {
		Repository struct {
			PullRequests struct{ Nodes []mergedPR }
		}
	}
	if err := c.query(ctx, mergedPRQuery, map[string]any{"owner": owner, "name": name}, &v); err != nil {
		return nil, err
	}
	return v.Repository.PullRequests.Nodes, nil
}
