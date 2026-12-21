// Command collector gathers open PR/issue and release data for the repos in
// a config file and writes it as JSON.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

type config struct {
	Orgs    []string `yaml:"orgs"`
	Include []string `yaml:"include"`
	Exclude []string `yaml:"exclude"`
	Mine    []string `yaml:"mine"`

	// Reviewers lists trusted reviewers per repo (owner/name) who are not in
	// MAINTAINERS.md. Their reviews count as maintainer responses.
	Reviewers map[string][]string `yaml:"reviewers"`
}

type output struct {
	CollectedAt time.Time    `json:"collected_at"`
	Failed      int          `json:"failed"`
	Repos       []RepoResult `json:"repos"`
}

func main() {
	cfgPath := flag.String("config", "config/repos.yaml", "repo list")
	outPath := flag.String("out", "data/latest.json", "output file")
	flag.Parse()

	if err := run(*cfgPath, *outPath); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(cfgPath, outPath string) error {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return err
	}
	var cfg config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return fmt.Errorf("parse %s: %w", cfgPath, err)
	}

	token, err := findToken()
	if err != nil {
		return err
	}
	client := &ghClient{token: token, wait: 3 * time.Second}
	now := time.Now().UTC()
	out := output{CollectedAt: now}

	ctx := context.Background()
	var decisions []Decision
	for _, org := range cfg.Orgs {
		repos, err := listOrgRepos(ctx, client, org)
		if err != nil {
			return fmt.Errorf("list %s: %w", org, err)
		}
		decisions = append(decisions, decide(repos, cfg.Include, cfg.Exclude, cfg.Mine)...)
	}
	var names []string
	for _, d := range decisions {
		if d.Included {
			names = append(names, d.Full())
		}
	}
	// include/mine entries from orgs we don't scan are collected as-is.
	extras := extraRepos(decisions, cfg.Include, cfg.Mine)
	excluded := map[string]bool{}
	for _, e := range cfg.Exclude {
		excluded[strings.ToLower(e)] = true
	}
	for _, e := range extras {
		if !excluded[strings.ToLower(e)] {
			names = append(names, e)
		}
	}
	sort.Strings(names)
	prev := loadPrevious(outPath)
	logRepoChanges(prev, names)

	mine := map[string]bool{}
	for _, m := range cfg.Mine {
		mine[strings.ToLower(m)] = true
	}
	cachePath := filepath.Join(filepath.Dir(outPath), "triage-cache.json")
	cache := loadTriageCache(cachePath)
	reviewers := map[string][]string{}
	for k, v := range cfg.Reviewers {
		reviewers[strings.ToLower(k)] = v
	}
	for _, full := range names {
		owner, name, ok := strings.Cut(full, "/")
		if !ok {
			return fmt.Errorf("bad repo %q, want owner/name", full)
		}
		res, err := collectRepo(ctx, client, owner, name, now)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", full, err)
			out.Failed++
			res = staleResult(prev, owner, name, err)
		} else {
			addFromClone(ctx, &res, now)
			if res.UnreleasedNote != "" {
				fmt.Fprintf(os.Stderr, "%s: unreleased unknown: %s\n", full, res.UnreleasedNote)
			}
			if res.DependenciesNote != "" {
				fmt.Fprintf(os.Stderr, "%s: go.mod date unknown: %s\n", full, res.DependenciesNote)
			}
		}
		res.Mine = mine[strings.ToLower(full)]
		if res.Mine && res.Error == "" {
			maintainers, err := fetchMaintainers(ctx, client, &res, reviewers[strings.ToLower(full)])
			if err != nil {
				res.QueueNote, res.IssueQueueNote = err.Error(), err.Error()
			} else {
				addQueue(ctx, client, &res, cache, maintainers)
				addIssueQueue(ctx, client, &res, maintainers, now)
			}
		}
		out.Repos = append(out.Repos, res)
	}
	fmt.Fprintln(os.Stderr, client.usage())

	if len(decisions) > 0 {
		db, err := json.MarshalIndent(discoveryFile{GeneratedAt: now, Repos: decisions}, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(filepath.Dir(outPath), "discovery.json"), append(db, '\n'), 0o644); err != nil {
			return err
		}
	}

	if err := cache.save(cachePath, out.Repos); err != nil {
		fmt.Fprintln(os.Stderr, "triage cache:", err)
	}

	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(outPath, append(b, '\n'), 0o644)
}

// findToken uses GITHUB_TOKEN (set in Actions), falling back to `gh auth token`
// for local runs.
func findToken() (string, error) {
	if t := os.Getenv("GITHUB_TOKEN"); t != "" {
		return t, nil
	}
	if t := os.Getenv("GH_TOKEN"); t != "" {
		return t, nil
	}
	b, err := exec.Command("gh", "auth", "token").Output()
	if err != nil {
		return "", fmt.Errorf("no GITHUB_TOKEN set and `gh auth token` failed: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// loadPrevious reads the last run's output; nil if there is none to read.
func loadPrevious(path string) *output {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var prev output
	if err := json.Unmarshal(raw, &prev); err != nil {
		fmt.Fprintln(os.Stderr, "previous output unreadable:", err)
		return nil
	}
	return &prev
}

// staleResult stands in for a repo that failed to collect. It keeps the
// previous run's data, marked with when that data was collected. A repo with no
// earlier data has only the error.
func staleResult(prev *output, owner, name string, cause error) RepoResult {
	if prev != nil {
		for _, r := range prev.Repos {
			if !strings.EqualFold(r.Owner, owner) || !strings.EqualFold(r.Name, name) || r.PRs == nil {
				continue
			}
			if r.StaleSince == nil { // otherwise it was already stale: keep the older date
				at := prev.CollectedAt
				r.StaleSince = &at
			}
			r.Error = cause.Error()
			return r
		}
	}
	return RepoResult{Owner: owner, Name: name, Error: cause.Error()}
}

// logRepoChanges prints repos added or dropped since the previous output.
func logRepoChanges(prev *output, cur []string) {
	if prev == nil {
		return
	}
	var names []string
	for _, r := range prev.Repos {
		names = append(names, r.Owner+"/"+r.Name)
	}
	added, dropped := diffRepos(names, cur)
	for _, a := range added {
		fmt.Fprintln(os.Stderr, "repo added:", a)
	}
	for _, d := range dropped {
		fmt.Fprintln(os.Stderr, "repo dropped:", d)
	}
}
