package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Unreleased describes default-branch code that is not in the latest release.
//
// Commits are those reachable from the default branch but not from the base
// tag (git's tag..branch), merge commits excluded. When the tag lives on a
// release branch, commits cherry-picked to both branches are counted here
// too, so the numbers can overstate what is really unreleased.
type Unreleased struct {
	BaseTag            string   `json:"base_tag"`
	BaseSource         string   `json:"base_source"` // "release" or "tag" (highest semver tag)
	HumanCommits       int      `json:"human_commits"`
	BotCommits         int      `json:"bot_commits"`
	OldestHumanAgeDays *float64 `json:"oldest_human_age_days"` // null when no human commits
	OldestBotAgeDays   *float64 `json:"oldest_bot_age_days"`   // null when no bot commits
	LinesAdded         int      `json:"lines_added"`           // all commits, excluding vendor/
	LinesDeleted       int      `json:"lines_deleted"`
}

// addFromClone makes one temporary clone and fills the metrics that need
// commit history: res.Unreleased and res.Dependencies. On any failure the
// affected field stays null (unknown, never zero) with a note saying why; it
// never fails the repo.
func addFromClone(ctx context.Context, res *RepoResult, now time.Time) {
	if res.DefaultBranch == "" {
		res.UnreleasedNote, res.DependenciesNote = "no default branch", "no default branch"
		return
	}
	dir, err := os.MkdirTemp("", "collector-clone-")
	if err != nil {
		res.UnreleasedNote, res.DependenciesNote = err.Error(), err.Error()
		return
	}
	defer os.RemoveAll(dir)

	url := fmt.Sprintf("https://github.com/%s/%s.git", res.Owner, res.Name)
	// Public repos need no credentials, so the token is never given to git.
	// Blobs are fetched on demand by the diff.
	if _, err := git(ctx, "", "clone", "--bare", "--quiet", "--filter=blob:none", url, dir); err != nil {
		msg := "clone failed: " + err.Error()
		res.UnreleasedNote, res.DependenciesNote = msg, msg
		return
	}
	var relTag string
	if res.LastRelease != nil {
		relTag = res.LastRelease.Tag
	}
	u, note, err := computeUnreleased(ctx, dir, res.DefaultBranch, relTag, now)
	if err != nil {
		res.UnreleasedNote = err.Error()
	} else {
		res.Unreleased, res.UnreleasedNote = u, note
	}

	d, note, err := computeGoModChange(ctx, dir, res.DefaultBranch, now)
	switch {
	case err != nil:
		res.DependenciesNote = err.Error()
	case d != nil:
		// Keep what the GraphQL pass already found about bot merges.
		if res.Dependencies != nil {
			d.BotMergedAt, d.BotMergedAgeDay = res.Dependencies.BotMergedAt, res.Dependencies.BotMergedAgeDay
		}
		res.Dependencies = d
	default:
		res.DependenciesNote = note
	}
}

// computeUnreleased inspects the git dir. It returns a nil *Unreleased and a
// note when there is no usable base tag.
func computeUnreleased(ctx context.Context, dir, branch, releaseTag string, now time.Time) (*Unreleased, string, error) {
	tag, source := "", ""
	if releaseTag != "" && gitOK(ctx, dir, "rev-parse", "--verify", "--quiet", "refs/tags/"+releaseTag+"^{commit}") {
		tag, source = releaseTag, "release"
	} else {
		out, err := git(ctx, dir, "tag", "--list")
		if err != nil {
			return nil, "", err
		}
		if t := highestSemver(strings.Fields(out)); t != "" {
			tag, source = t, "tag"
		}
	}
	if tag == "" {
		return nil, "no release or semver tag to compare against", nil
	}
	base := "refs/tags/" + tag
	head := "refs/heads/" + branch

	// Author and committer dates are both RFC 3339; the committer date is
	// when the commit landed (squash and rebase merges rewrite it).
	logOut, err := git(ctx, dir, "log", "--no-merges", "--format=%cI%x09%an%x09%ae", base+".."+head)
	if err != nil {
		return nil, "", err
	}
	u := &Unreleased{BaseTag: tag, BaseSource: source}
	for _, line := range strings.Split(strings.TrimSpace(logOut), "\n") {
		if line == "" {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 3 {
			return nil, "", errUnexpectedLog(line)
		}
		when, err := time.Parse(time.RFC3339, f[0])
		if err != nil {
			return nil, "", err
		}
		age := round1(now.Sub(when).Hours() / 24)
		if isBotCommit(f[1], f[2]) {
			u.BotCommits++
			if u.OldestBotAgeDays == nil || age > *u.OldestBotAgeDays {
				u.OldestBotAgeDays = &age
			}
		} else {
			u.HumanCommits++
			if u.OldestHumanAgeDays == nil || age > *u.OldestHumanAgeDays {
				u.OldestHumanAgeDays = &age
			}
		}
	}

	// Three dots diff from the merge base, which is right when the tag sits
	// on a release branch.
	numstat, err := git(ctx, dir, "diff", "--numstat", base+"..."+head, "--", ".", ":(exclude)vendor")
	if err != nil {
		return nil, "", err
	}
	u.LinesAdded, u.LinesDeleted = sumNumstat(numstat)
	return u, "", nil
}

// isBotCommit reports whether a commit author is a GitHub App bot such as
// dependabot[bot] or renovate[bot].
func isBotCommit(name, email string) bool {
	return strings.HasSuffix(name, "[bot]") || strings.Contains(email, "[bot]@users.noreply.github.com")
}

// sumNumstat totals `git diff --numstat` output. Binary files ("-") count as 0.
func sumNumstat(s string) (added, deleted int) {
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		a, errA := strconv.Atoi(f[0])
		d, errD := strconv.Atoi(f[1])
		if errA == nil && errD == nil {
			added += a
			deleted += d
		}
	}
	return
}

var semverRe = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)$`)

// highestSemver returns the highest stable (no prerelease suffix) vX.Y.Z tag,
// or "" if there is none.
func highestSemver(tags []string) string {
	best, bestV := "", [3]int{}
	for _, t := range tags {
		m := semverRe.FindStringSubmatch(t)
		if m == nil {
			continue
		}
		var v [3]int
		for i := range v {
			v[i], _ = strconv.Atoi(m[i+1])
		}
		if best == "" || v[0] > bestV[0] ||
			v[0] == bestV[0] && (v[1] > bestV[1] || v[1] == bestV[1] && v[2] > bestV[2]) {
			best, bestV = t, v
		}
	}
	return best
}

// git runs git in dir (or the current directory if empty) and returns stdout.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if dir != "" {
		cmd.Env = append(cmd.Env, "GIT_DIR="+dir)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}

func gitOK(ctx context.Context, dir string, args ...string) bool {
	_, err := git(ctx, dir, args...)
	return err == nil
}

func errUnexpectedLog(line string) error { return fmt.Errorf("unexpected git log line %q", line) }
