package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestGoModChange(t *testing.T) {
	f := newFixture(t)
	f.human(300, map[string]string{"go.mod": "a\n"})
	f.bot(40, map[string]string{"go.mod": "b\n"})
	f.human(5, map[string]string{"main.go": "x\n"}) // not go.mod

	d, note, err := computeGoModChange(context.Background(), filepath.Join(f.dir, ".git"), "main", now)
	if err != nil || note != "" || d == nil {
		t.Fatalf("d %v note %q err %v", d, note, err)
	}
	if *d.GoModAgeDays != 40 || !d.GoModChangeBot {
		t.Errorf("age %v bot %v, want 40 and true", *d.GoModAgeDays, d.GoModChangeBot)
	}
}

func TestGoModChangeHumanAndMissing(t *testing.T) {
	f := newFixture(t)
	f.human(10, map[string]string{"main.go": "x\n"})
	dir := filepath.Join(f.dir, ".git")
	d, note, err := computeGoModChange(context.Background(), dir, "main", now)
	if err != nil || d != nil || note == "" {
		t.Fatalf("no go.mod: d %v note %q err %v", d, note, err)
	}
	f.human(3, map[string]string{"go.mod": "m\n"})
	d, _, _ = computeGoModChange(context.Background(), dir, "main", now)
	if d == nil || *d.GoModAgeDays != 3 || d.GoModChangeBot {
		t.Errorf("got %+v", d)
	}
}

func TestLastBotMerge(t *testing.T) {
	mk := func(login string, daysAgo float64) mergedPR {
		at := ago(daysAgo)
		p := mergedPR{MergedAt: &at}
		p.Author = &struct {
			Login string `json:"login"`
		}{login}
		return p
	}
	prs := []mergedPR{mk("alice", 1), mk("github-actions", 2), mk("dependabot", 30), mk("renovate", 10), mk("app/dependabot", 60)}
	got := lastBotMerge(prs)
	if got == nil || !got.Equal(ago(10).Truncate(time.Nanosecond)) {
		t.Errorf("got %v, want 10 days ago", got)
	}
	if lastBotMerge([]mergedPR{mk("alice", 1), {}}) != nil {
		t.Error("want nil with no bot merges")
	}
}
