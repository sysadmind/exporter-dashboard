package main

import (
	"testing"
	"time"
)

func TestParseMaintainers(t *testing.T) {
	got := parseMaintainers("* Ben <superq@gmail.com> @superq\n* Joe <j@x.io> @SysAdmind\n@wrouesnel, see foo.@bar")
	for _, w := range []string{"superq", "sysadmind", "wrouesnel"} {
		if !got[w] {
			t.Errorf("missing %s in %v", w, got)
		}
	}
	if got["gmail"] || got["bar"] || len(got) != 3 {
		t.Errorf("email or dotted handle matched: %v", got)
	}
}

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func hrs(h int) time.Time { return t0.Add(time.Duration(h) * time.Hour) }

func slimBy(login string) item {
	p := prWith("SUCCESS", "", "MERGEABLE", 5)
	p.CreatedAt = t0
	p.Author = &struct {
		Login    string `json:"login"`
		Typename string `json:"__typename"`
	}{login, "User"}
	return p
}

func addComment(h *fullPR, who string, at time.Time) {
	h.Comments.Nodes = append(h.Comments.Nodes, struct {
		Author    *login    `json:"author"`
		CreatedAt time.Time `json:"createdAt"`
	}{&login{who}, at})
}

func addCommit(h *fullPR, oid, msg string, parents int, at time.Time) {
	var n struct {
		Commit struct {
			Oid           string    `json:"oid"`
			Message       string    `json:"message"`
			CommittedDate time.Time `json:"committedDate"`
			Parents       struct {
				TotalCount int `json:"totalCount"`
			} `json:"parents"`
		} `json:"commit"`
	}
	n.Commit.Oid, n.Commit.Message, n.Commit.CommittedDate = oid, msg, at
	n.Commit.Parents.TotalCount = parents
	h.Commits.Nodes = append(h.Commits.Nodes, n)
}

var maint = map[string]bool{"joe": true}

func TestFactsNoMaintainerResponse(t *testing.T) {
	var h fullPR
	addComment(&h, "someone", hrs(5)) // a non-maintainer does not count
	addCommit(&h, "a", "x\n\nSigned-off-by: A", 1, hrs(1))
	f := computeFacts(slimBy("alice"), h, maint)
	if f.LastMaintainer != nil || f.WaitingSince == nil || !f.WaitingSince.Equal(t0) || f.Unsigned {
		t.Errorf("got %+v", f)
	}
}

func TestFactsAuthorOwesResponse(t *testing.T) {
	var h fullPR
	addCommit(&h, "a", "Signed-off-by: A", 1, hrs(1))
	addComment(&h, "joe", hrs(10))
	f := computeFacts(slimBy("alice"), h, maint)
	if f.LastMaintainer == nil || f.WaitingSince != nil {
		t.Fatalf("want waiting on author, got %+v", f)
	}
	if got := classifyFull(slimBy("alice"), f); got.Section != SecAuthor || !got.Since.Equal(hrs(10)) {
		t.Errorf("got %s since %v", got.Section, got.Since)
	}
}

func TestFactsAuthorPushedAfterReview(t *testing.T) {
	var h fullPR
	addCommit(&h, "a", "Signed-off-by: A", 1, hrs(1))
	addComment(&h, "joe", hrs(10))
	addCommit(&h, "b", "Signed-off-by: A", 1, hrs(20))
	addComment(&h, "alice", hrs(30))
	f := computeFacts(slimBy("alice"), h, maint)
	if f.WaitingSince == nil || !f.WaitingSince.Equal(hrs(20)) {
		t.Fatalf("wait should start at first author action after review: %+v", f)
	}
	got := classifyFull(slimBy("alice"), f)
	if got.Section != SecQuick || !contains(got.Notes, "updated since review") {
		t.Errorf("got %s %v", got.Section, got.Notes)
	}
}

func TestUnsignedAndUnresolvedBlockQuick(t *testing.T) {
	var h fullPR
	addCommit(&h, "a", "no sign-off", 1, hrs(1))
	f := computeFacts(slimBy("alice"), h, maint)
	got := classifyFull(slimBy("alice"), f)
	if got.Section != SecReview || !contains(got.Notes, "missing DCO") {
		t.Errorf("unsigned: got %s %v", got.Section, got.Notes)
	}

	var h2 fullPR
	addCommit(&h2, "a", "Signed-off-by: A", 1, hrs(1))
	h2.ReviewThreads.Nodes = append(h2.ReviewThreads.Nodes, struct {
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
	}{First: struct {
		Nodes []struct {
			Author *login `json:"author"`
		} `json:"nodes"`
	}{Nodes: []struct {
		Author *login `json:"author"`
	}{{&login{"joe"}}}}})
	f = computeFacts(slimBy("alice"), h2, maint)
	got = classifyFull(slimBy("alice"), f)
	if f.Unresolved != 1 || got.Section != SecReview || !contains(got.Notes, "1 unresolved thread") {
		t.Errorf("unresolved: got %s %v %+v", got.Section, got.Notes, f)
	}
}

func approvedPR(oid string) (item, fullPR) {
	p := slimBy("alice")
	p.ReviewDecision = "APPROVED"
	var h fullPR
	addCommit(&h, "a", "Signed-off-by: A", 1, hrs(1))
	addCommit(&h, "b", "Merge branch", 2, hrs(2))
	h.Reviews.Nodes = append(h.Reviews.Nodes, struct {
		Author      *login    `json:"author"`
		State       string    `json:"state"`
		SubmittedAt time.Time `json:"submittedAt"`
		Commit      *struct {
			Oid string `json:"oid"`
		} `json:"commit"`
	}{&login{"joe"}, "APPROVED", hrs(3), &struct {
		Oid string `json:"oid"`
	}{oid}})
	return p, h
}

func TestApprovalCoversMergeCommitsOnly(t *testing.T) {
	p, h := approvedPR("a") // approved "a"; only a merge commit "b" follows
	if f := computeFacts(p, h, maint); !f.CurrentApproval {
		t.Errorf("approval should cover commits behind a trailing merge commit: %+v", f)
	}
	addCommit(&h, "c", "Signed-off-by: A", 1, hrs(4)) // a real push after approval
	if f := computeFacts(p, h, maint); f.CurrentApproval {
		t.Errorf("approval should be outdated after a push: %+v", f)
	}
	got := classifyFull(p, computeFacts(p, h, maint))
	if !contains(got.Notes, "approval outdated") || got.Section == SecMerge {
		t.Errorf("got %s %v", got.Section, got.Notes)
	}
}

func TestApprovalIgnoresNonMaintainers(t *testing.T) {
	p, h := approvedPR("b")
	if f := computeFacts(p, h, map[string]bool{"other": true}); f.CurrentApproval {
		t.Error("approval by a non-maintainer should not count")
	}
	got := classifyFull(p, computeFacts(p, h, maint))
	if got.Section != SecMerge {
		t.Errorf("got %s", got.Section)
	}
}

func TestSortQueue(t *testing.T) {
	a, b := hrs(1), hrs(2)
	q := []QueueItem{
		{Number: 1, Section: SecCI, Since: &a},
		{Number: 2, Section: SecReview, Since: &b},
		{Number: 3, Section: SecReview, Since: &a},
		{Number: 4, Section: SecMerge, Since: &b},
	}
	sortQueue(q)
	want := []int{4, 3, 2, 1}
	for i, n := range want {
		if q[i].Number != n {
			t.Fatalf("order: got %v", q)
		}
	}
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}
