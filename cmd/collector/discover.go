package main

import (
	"context"
	"sort"
	"strings"
	"time"
)

// OrgRepo is what we know about a repo from listing its org.
type OrgRepo struct {
	Owner       string `json:"owner"`
	Name        string `json:"name"`
	Archived    bool   `json:"archived"`
	Fork        bool   `json:"fork"`
	Language    string `json:"language,omitempty"`
	Description string `json:"description,omitempty"`
	PushedAt    string `json:"pushed_at,omitempty"`
}

func (r OrgRepo) Full() string { return r.Owner + "/" + r.Name }

// Decision records whether a repo is collected, and why or why not.
type Decision struct {
	OrgRepo
	Included bool   `json:"included"`
	Reason   string `json:"reason"`
}

type discoveryFile struct {
	GeneratedAt time.Time  `json:"generated_at"`
	Repos       []Decision `json:"repos"`
}

const orgReposQuery = `
query($org: String!, $after: String) {
  organization(login: $org) {
    repositories(first: 100, after: $after) {
      pageInfo { hasNextPage endCursor }
      nodes { name isArchived isFork description pushedAt primaryLanguage { name } }
    }
  }
}`

// listOrgRepos returns every repo in the org, archived and forks included.
func listOrgRepos(ctx context.Context, c *ghClient, org string) ([]OrgRepo, error) {
	var out []OrgRepo
	var after any
	for {
		var resp struct {
			Organization struct {
				Repositories struct {
					PageInfo struct {
						HasNextPage bool
						EndCursor   string
					}
					Nodes []struct {
						Name            string
						IsArchived      bool
						IsFork          bool
						Description     string
						PushedAt        string
						PrimaryLanguage *struct{ Name string }
					}
				}
			}
		}
		if err := c.query(ctx, orgReposQuery, map[string]any{"org": org, "after": after}, &resp); err != nil {
			return nil, err
		}
		for _, n := range resp.Organization.Repositories.Nodes {
			r := OrgRepo{Owner: org, Name: n.Name, Archived: n.IsArchived, Fork: n.IsFork, Description: n.Description, PushedAt: n.PushedAt}
			if n.PrimaryLanguage != nil {
				r.Language = n.PrimaryLanguage.Name
			}
			out = append(out, r)
		}
		p := resp.Organization.Repositories.PageInfo
		if !p.HasNextPage {
			return out, nil
		}
		after = p.EndCursor
	}
}

func isExporterName(name string) bool {
	n := strings.ToLower(name)
	return strings.HasSuffix(n, "_exporter") || strings.HasSuffix(n, "-exporter")
}

// decide applies the discovery rules to the listed repos. Precedence:
// exclude, then include/mine, then archived, fork, and finally the name.
func decide(repos []OrgRepo, include, exclude, mine []string) []Decision {
	set := func(l []string) map[string]bool {
		m := map[string]bool{}
		for _, s := range l {
			m[strings.ToLower(s)] = true
		}
		return m
	}
	inc, exc, mn := set(include), set(exclude), set(mine)

	var out []Decision
	for _, r := range repos {
		key := strings.ToLower(r.Full())
		d := Decision{OrgRepo: r}
		switch {
		case exc[key]:
			d.Reason = "excluded in config"
		case inc[key]:
			d.Included, d.Reason = true, "included in config"
		case mn[key]:
			d.Included, d.Reason = true, "listed under mine"
		case r.Archived:
			d.Reason = "archived"
		case r.Fork:
			d.Reason = "fork"
		case isExporterName(r.Name):
			d.Included, d.Reason = true, "name ends in exporter"
		default:
			d.Reason = "name does not end in _exporter or -exporter"
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Full() < out[j].Full() })
	return out
}

// extraRepos returns include/mine entries that discovery didn't list (for
// example repos in orgs that aren't scanned), so they are still collected.
func extraRepos(decisions []Decision, include, mine []string) []string {
	seen := map[string]bool{}
	for _, d := range decisions {
		seen[strings.ToLower(d.Full())] = true
	}
	var out []string
	for _, l := range [][]string{include, mine} {
		for _, s := range l {
			if !seen[strings.ToLower(s)] {
				seen[strings.ToLower(s)] = true
				out = append(out, s)
			}
		}
	}
	return out
}

// diffRepos returns names in cur that are not in prev, and the reverse.
func diffRepos(prev, cur []string) (added, dropped []string) {
	p, c := map[string]bool{}, map[string]bool{}
	for _, s := range prev {
		p[s] = true
	}
	for _, s := range cur {
		c[s] = true
		if !p[s] {
			added = append(added, s)
		}
	}
	for _, s := range prev {
		if !c[s] {
			dropped = append(dropped, s)
		}
	}
	sort.Strings(added)
	sort.Strings(dropped)
	return
}
