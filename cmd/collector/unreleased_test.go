package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// fixtureRepo builds a throwaway git repo and returns helpers to commit to it.
type fixtureRepo struct {
	t   *testing.T
	dir string
}

func newFixture(t *testing.T) *fixtureRepo {
	dir := t.TempDir()
	f := &fixtureRepo{t: t, dir: dir}
	f.git(nil, "init", "-q", "-b", "main")
	return f
}

func (f *fixtureRepo) git(env []string, args ...string) {
	f.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = f.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	cmd.Env = append(cmd.Env, env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// commit writes files and commits as the given author, daysAgo before `now`.
func (f *fixtureRepo) commit(author, email string, daysAgo float64, files map[string]string) {
	f.t.Helper()
	for name, content := range files {
		p := filepath.Join(f.dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	date := ago(daysAgo).Format(time.RFC3339)
	f.git([]string{
		"GIT_AUTHOR_NAME=" + author, "GIT_AUTHOR_EMAIL=" + email, "GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=" + author, "GIT_COMMITTER_EMAIL=" + email, "GIT_COMMITTER_DATE=" + date,
	}, "add", "-A")
	f.git([]string{
		"GIT_AUTHOR_NAME=" + author, "GIT_AUTHOR_EMAIL=" + email, "GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=" + author, "GIT_COMMITTER_EMAIL=" + email, "GIT_COMMITTER_DATE=" + date,
	}, "commit", "-q", "-m", "c")
}

func (f *fixtureRepo) human(daysAgo float64, files map[string]string) {
	f.commit("Alice", "alice@example.com", daysAgo, files)
}

func (f *fixtureRepo) bot(daysAgo float64, files map[string]string) {
	f.commit("dependabot[bot]", "49699333+dependabot[bot]@users.noreply.github.com", daysAgo, files)
}

func TestUnreleasedCounts(t *testing.T) {
	f := newFixture(t)
	f.human(400, map[string]string{"a.go": "1\n2\n3\n"})
	f.git(nil, "tag", "v1.2.0")
	f.human(100, map[string]string{"a.go": "1\n2\n3\n4\n"}) // +1
	f.bot(50, map[string]string{"go.mod": "x\ny\n"})        // +2
	f.human(10, map[string]string{"b.go": "q\n"})           // +1
	// vendor/ is excluded from line counts but its commit still counts.
	f.human(5, map[string]string{"vendor/dep/d.go": "1\n2\n3\n4\n5\n"})

	u, note, err := computeUnreleased(context.Background(), filepath.Join(f.dir, ".git"), "main", "v1.2.0", now)
	if err != nil || note != "" {
		t.Fatalf("err %v note %q", err, note)
	}
	if u.BaseTag != "v1.2.0" || u.BaseSource != "release" {
		t.Errorf("base %s/%s", u.BaseTag, u.BaseSource)
	}
	if u.HumanCommits != 3 || u.BotCommits != 1 {
		t.Errorf("commits human %d bot %d, want 3 and 1", u.HumanCommits, u.BotCommits)
	}
	if u.OldestHumanAgeDays == nil || *u.OldestHumanAgeDays != 100 {
		t.Errorf("oldest human %v, want 100", u.OldestHumanAgeDays)
	}
	if u.OldestBotAgeDays == nil || *u.OldestBotAgeDays != 50 {
		t.Errorf("oldest bot %v, want 50", u.OldestBotAgeDays)
	}
	if u.LinesAdded != 4 || u.LinesDeleted != 0 {
		t.Errorf("lines +%d -%d, want +4 -0", u.LinesAdded, u.LinesDeleted)
	}
}

func TestUnreleasedNothingNewIsZeroNotUnknown(t *testing.T) {
	f := newFixture(t)
	f.human(10, map[string]string{"a.go": "1\n"})
	f.git(nil, "tag", "v1.0.0")
	u, _, err := computeUnreleased(context.Background(), filepath.Join(f.dir, ".git"), "main", "v1.0.0", now)
	if err != nil || u == nil {
		t.Fatalf("u %v err %v", u, err)
	}
	if u.HumanCommits != 0 || u.BotCommits != 0 || u.OldestHumanAgeDays != nil || u.OldestBotAgeDays != nil {
		t.Errorf("want zero commits and null ages, got %+v", u)
	}
}

func TestUnreleasedNoReleaseNoTagsIsUnknown(t *testing.T) {
	f := newFixture(t)
	f.human(10, map[string]string{"a.go": "1\n"})
	u, note, err := computeUnreleased(context.Background(), filepath.Join(f.dir, ".git"), "main", "", now)
	if err != nil || u != nil || note == "" {
		t.Fatalf("want nil result with a note, got %v %q %v", u, note, err)
	}
}

func TestUnreleasedFallsBackToHighestSemverTag(t *testing.T) {
	f := newFixture(t)
	f.human(300, map[string]string{"a.go": "1\n"})
	f.git(nil, "tag", "v0.9.0")
	f.human(200, map[string]string{"a.go": "2\n"})
	f.git(nil, "tag", "v0.10.0") // numerically above v0.9.0
	f.git(nil, "tag", "v1.0.0-rc1")
	f.human(1, map[string]string{"a.go": "3\n"})
	// The release's tag was deleted, so the release name can't be resolved.
	u, _, err := computeUnreleased(context.Background(), filepath.Join(f.dir, ".git"), "main", "v9.9.9", now)
	if err != nil || u == nil {
		t.Fatalf("u %v err %v", u, err)
	}
	if u.BaseTag != "v0.10.0" || u.BaseSource != "tag" || u.HumanCommits != 1 {
		t.Errorf("got %+v", u)
	}
}

func TestUnreleasedReleaseBranch(t *testing.T) {
	f := newFixture(t)
	f.human(300, map[string]string{"a.go": "1\n"})
	f.git(nil, "checkout", "-q", "-b", "release-1.0")
	f.human(250, map[string]string{"fix.go": "f\n"}) // only on the release branch
	f.git(nil, "tag", "v1.0.1")
	f.git(nil, "checkout", "-q", "main")
	f.human(100, map[string]string{"a.go": "1\n2\n"})
	f.human(20, map[string]string{"c.go": "c\n"})

	u, _, err := computeUnreleased(context.Background(), filepath.Join(f.dir, ".git"), "main", "v1.0.1", now)
	if err != nil || u == nil {
		t.Fatalf("u %v err %v", u, err)
	}
	// The release-branch fix is not on main and must not be counted; both
	// main commits are. Lines come from the merge base, so fix.go is absent.
	if u.HumanCommits != 2 || u.LinesAdded != 2 || u.LinesDeleted != 0 {
		t.Errorf("got %+v", u)
	}
}

func TestUnreleasedIgnoresMergeCommits(t *testing.T) {
	f := newFixture(t)
	f.human(100, map[string]string{"a.go": "1\n"})
	f.git(nil, "tag", "v1.0.0")
	f.git(nil, "checkout", "-q", "-b", "feat")
	f.human(20, map[string]string{"b.go": "b\n"})
	f.git(nil, "checkout", "-q", "main")
	f.human(10, map[string]string{"c.go": "c\n"})
	f.git([]string{"GIT_AUTHOR_NAME=M", "GIT_AUTHOR_EMAIL=m@example.com", "GIT_COMMITTER_NAME=M", "GIT_COMMITTER_EMAIL=m@example.com"},
		"merge", "-q", "--no-ff", "-m", "merge", "feat")
	u, _, err := computeUnreleased(context.Background(), filepath.Join(f.dir, ".git"), "main", "v1.0.0", now)
	if err != nil || u == nil {
		t.Fatalf("u %v err %v", u, err)
	}
	if u.HumanCommits != 2 {
		t.Errorf("human commits %d, want 2 (merge commit excluded)", u.HumanCommits)
	}
}

func TestHighestSemver(t *testing.T) {
	cases := []struct {
		tags []string
		want string
	}{
		{nil, ""},
		{[]string{"latest", "v1.0.0-rc1", "nightly"}, ""},
		{[]string{"v0.9.0", "v0.10.0", "v0.2.11"}, "v0.10.0"},
		{[]string{"1.2.3", "1.2.4"}, "1.2.4"},
		{[]string{"v1.9.9", "v2.0.0", "v1.10.0"}, "v2.0.0"},
	}
	for _, c := range cases {
		if got := highestSemver(c.tags); got != c.want {
			t.Errorf("%v: got %q want %q", c.tags, got, c.want)
		}
	}
}

func TestIsBotCommit(t *testing.T) {
	cases := []struct {
		name, email string
		want        bool
	}{
		{"dependabot[bot]", "49699333+dependabot[bot]@users.noreply.github.com", true},
		{"renovate[bot]", "29139614+renovate[bot]@users.noreply.github.com", true},
		{"Alice", "alice@example.com", false},
		{"Bot Fan", "botfan@example.com", false},
	}
	for _, c := range cases {
		if got := isBotCommit(c.name, c.email); got != c.want {
			t.Errorf("%s: got %v", c.name, got)
		}
	}
}

func TestSumNumstatSkipsBinary(t *testing.T) {
	a, d := sumNumstat("3\t1\ta.go\n-\t-\timg.png\n2\t0\tb.go\n")
	if a != 5 || d != 1 {
		t.Errorf("got +%d -%d", a, d)
	}
}
