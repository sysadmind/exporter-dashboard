package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func issue(t *testing.T, createdAgo float64, comments string, total int, linked string) issueNode {
	t.Helper()
	var n issueNode
	raw := fmt.Sprintf(`{"number":1,"createdAt":%q,"author":{"login":"alice"},
		"comments":{"totalCount":%d,"nodes":[%s]},"closedByPullRequestsReferences":{"nodes":[%s]}}`,
		ago(createdAgo).Format(time.RFC3339), total, comments, linked)
	if err := json.Unmarshal([]byte(raw), &n); err != nil {
		t.Fatal(err)
	}
	return n
}

func comment(who, typ string, daysAgo float64) string {
	return fmt.Sprintf(`{"createdAt":%q,"author":{"login":%q,"__typename":%q}}`, ago(daysAgo).Format(time.RFC3339), who, typ)
}

func TestClassifyIssue(t *testing.T) {
	m := map[string]bool{"joe": true}
	tests := []struct {
		name, want, note string
		n                issueNode
	}{
		{"new, no reply", IssueResponse, "", issue(t, 5, "", 0, "")},
		{"bot reply does not count", IssueResponse, "", issue(t, 5, comment("x", "Bot", 1), 1, "")},
		{"old, never answered", IssueStale, "never answered", issue(t, 200, "", 0, "")},
		{"bot comment does not revive", IssueStale, "never answered", issue(t, 200, comment("x", "Bot", 1), 1, "")},
		{"maintainer replied last", IssueActive, "", issue(t, 20, comment("Joe", "User", 2), 1, "")},
		{"user replied last", IssueActive, "waiting on maintainer", issue(t, 20, comment("joe", "User", 3)+","+comment("alice", "User", 2), 2, "")},
		{"unseen older comments", IssueActive, "waiting on maintainer", issue(t, 20, comment("bob", "User", 2), 80, "")},
		{"open linked PR wins", IssuePR, "", issue(t, 200, "", 0, `{"number":7,"state":"OPEN"}`)},
		{"closed linked PR ignored", IssueStale, "never answered", issue(t, 200, "", 0, `{"number":7,"state":"CLOSED"}`)},
	}
	for _, tt := range tests {
		got := classifyIssue(tt.n, m, now)
		if got.Section != tt.want || (tt.note != "" && !contains(got.Notes, tt.note)) || (tt.note == "" && len(got.Notes) != 0) {
			t.Errorf("%s: got %s %v", tt.name, got.Section, got.Notes)
		}
	}
}

func TestSortIssues(t *testing.T) {
	l := []IssueItem{
		{Number: 1, Section: IssueStale, LastActivity: ago(100)},
		{Number: 2, Section: IssueStale, LastActivity: ago(900)},
		{Number: 3, Section: IssueActive, Reactions: 9, LastActivity: ago(1)},
		{Number: 4, Section: IssueActive, Notes: []string{"waiting on maintainer"}, LastActivity: ago(1)},
		{Number: 5, Section: IssueResponse, LastActivity: ago(1)},
	}
	sortIssues(l)
	for i, want := range []int{5, 4, 3, 2, 1} {
		if l[i].Number != want {
			t.Fatalf("order: %+v", l)
		}
	}
}

func TestTrackRateLimit(t *testing.T) {
	c := &ghClient{}
	h := func(used, remaining, reset string) http.Header {
		h := http.Header{}
		h.Set("X-RateLimit-Used", used)
		h.Set("X-RateLimit-Remaining", remaining)
		h.Set("X-RateLimit-Limit", "1000")
		h.Set("X-RateLimit-Reset", reset)
		return h
	}
	if c.lowOnPoints() {
		t.Error("unknown limit must not count as low")
	}
	c.track(h("10", "990", "1"))
	c.track(h("15", "985", "1"))
	c.track(h("12", "988", "1")) // stale lower count: adds nothing
	c.track(h("2", "998", "2"))  // window reset
	if c.queries != 4 || c.spent != 1+5+2 || c.lowOnPoints() {
		t.Errorf("got %+v", c)
	}
	c.track(h("900", "100", "2"))
	if !c.lowOnPoints() {
		t.Error("want low")
	}
}

func TestRetriesGatewayErrorsAndUnknownMergeable(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		state := "UNKNOWN"
		switch calls {
		case 1:
			w.WriteHeader(http.StatusBadGateway)
			return
		case 3:
			state = "CONFLICTING"
		}
		fmt.Fprintf(w, `{"data":{"repository":{"pullRequests":{"pageInfo":{"hasNextPage":false},"nodes":[{"number":1,"mergeable":%q}]}}}}`, state)
	}))
	defer srv.Close()
	prs, err := fetchPRs(context.Background(), &ghClient{url: srv.URL}, map[string]any{})
	if err != nil || calls != 3 || len(prs) != 1 || prs[0].Mergeable != "CONFLICTING" {
		t.Fatalf("calls %d, prs %+v, err %v", calls, prs, err)
	}
}
