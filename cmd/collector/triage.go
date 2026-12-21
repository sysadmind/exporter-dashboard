package main

// Tier-1 triage: classify open PRs from cheap fields only (no comment,
// review or commit history). Tier 2 refines this for repos you maintain.

// Section names, in the order they are shown.
const (
	SecMerge   = "merge"   // approved, CI green, no conflicts
	SecQuick   = "quick"   // small, CI green, not yet reviewed or approved
	SecReview  = "review"  // CI green, needs a maintainer
	SecApprove = "approve" // CI held until a maintainer approves the workflow
	SecCI      = "ci"      // CI failing or pending
	SecRebase  = "rebase"  // conflicts with the base branch
	SecAuthor  = "author"  // changes requested, waiting on the author
	SecDraft   = "draft"
	SecBot     = "bot"
)

// QuickWinLines is the largest diff (additions + deletions) that counts as quick.
const QuickWinLines = 60

// Triage counts open PRs per section. Actionable is the sum of the sections a
// maintainer can act on now: merge, quick, review and approve.
type Triage struct {
	Sections   map[string]int `json:"sections"`
	Actionable int            `json:"actionable"`
}

// classifyPR returns the section of a PR using only slim fields.
func classifyPR(p item) string {
	switch {
	case p.IsDraft:
		return SecDraft
	case isBot(p):
		return SecBot
	case p.Mergeable == "CONFLICTING":
		return SecRebase
	case p.heldForApproval():
		return SecApprove
	case p.ciState() == "SUCCESS" && p.ReviewDecision == "APPROVED":
		return SecMerge
	case p.ReviewDecision == "CHANGES_REQUESTED":
		return SecAuthor
	case p.ciState() != "SUCCESS":
		return SecCI
	case p.Additions+p.Deletions <= QuickWinLines && p.ReviewDecision == "":
		return SecQuick
	default:
		return SecReview
	}
}

func triagePRs(prs []item) *Triage {
	t := &Triage{Sections: map[string]int{}}
	for _, s := range []string{SecMerge, SecQuick, SecReview, SecApprove, SecCI, SecRebase, SecAuthor, SecDraft, SecBot} {
		t.Sections[s] = 0
	}
	for _, p := range prs {
		s := classifyPR(p)
		t.Sections[s]++
		switch s {
		case SecMerge, SecQuick, SecReview, SecApprove:
			t.Actionable++
		}
	}
	return t
}

func (p item) head() *struct {
	StatusCheckRollup *struct{ State string } `json:"statusCheckRollup"`
	CheckSuites       struct {
		Nodes []struct {
			Conclusion string `json:"conclusion"`
		} `json:"nodes"`
	} `json:"checkSuites"`
} {
	if p.Commits == nil || len(p.Commits.Nodes) == 0 {
		return nil
	}
	return &p.Commits.Nodes[0].Commit
}

func (p item) ciState() string {
	if h := p.head(); h != nil && h.StatusCheckRollup != nil {
		return h.StatusCheckRollup.State
	}
	return ""
}

func (p item) heldForApproval() bool {
	if h := p.head(); h != nil {
		for _, s := range h.CheckSuites.Nodes {
			if s.Conclusion == "ACTION_REQUIRED" {
				return true
			}
		}
	}
	return false
}
