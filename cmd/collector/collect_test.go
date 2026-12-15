package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var now = time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

func ago(d float64) time.Time { return now.Add(-time.Duration(d * 24 * float64(time.Hour))) }

func TestStatsEmpty(t *testing.T) {
	s := stats(nil, now)
	if s.Count != 0 || s.MedianAge != nil || s.OldestAge != nil {
		t.Fatalf("empty stats should have null ages, got %+v", s)
	}
	for _, b := range bucketNames {
		if v, ok := s.Buckets[b]; !ok || v != 0 {
			t.Errorf("bucket %s = %d, %v; want present and 0", b, v, ok)
		}
	}
}

func TestStatsMedianOldest(t *testing.T) {
	odd := stats([]time.Time{ago(1), ago(10), ago(100)}, now)
	if *odd.MedianAge != 10 || *odd.OldestAge != 100 {
		t.Errorf("odd: median %v oldest %v", *odd.MedianAge, *odd.OldestAge)
	}
	even := stats([]time.Time{ago(10), ago(20), ago(30), ago(400)}, now)
	if *even.MedianAge != 25 || *even.OldestAge != 400 {
		t.Errorf("even: median %v oldest %v", *even.MedianAge, *even.OldestAge)
	}
}

func TestStatsBucketBoundaries(t *testing.T) {
	cases := []struct {
		age    float64
		bucket string
	}{
		{0, "under_30"}, {29.9, "under_30"},
		{30, "30_90"}, {90.9, "30_90"},
		{91, "91_365"}, {365.9, "91_365"},
		{366, "over_365"}, {3000, "over_365"},
	}
	for _, c := range cases {
		s := stats([]time.Time{ago(c.age)}, now)
		if s.Buckets[c.bucket] != 1 {
			t.Errorf("age %v: want bucket %s, got %v", c.age, c.bucket, s.Buckets)
		}
	}
}

func TestIsBot(t *testing.T) {
	mk := func(typ string) item {
		var i item
		i.Author = &struct {
			Login    string `json:"login"`
			Typename string `json:"__typename"`
		}{"x", typ}
		return i
	}
	if !isBot(mk("Bot")) || isBot(mk("User")) {
		t.Error("Bot/User classification wrong")
	}
	if isBot(item{}) { // deleted accounts have a null author
		t.Error("null author must not count as a bot")
	}
}

// fakeGitHub serves canned GraphQL responses based on which query it sees.
type fakeGitHub struct {
	meta    string   // JSON for the repository meta query
	prPages []string // JSON "nodes" arrays, one per page
	issues  string   // JSON nodes array, single page
	calls   int
}

func (f *fakeGitHub) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.calls++
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("missing auth header")
		}
		var req struct {
			Query     string
			Variables map[string]any
		}
		json.NewDecoder(r.Body).Decode(&req)
		page := func(nodes string, i, n int) string {
			next := "false"
			if i < n-1 {
				next = "true"
			}
			return fmt.Sprintf(`{"totalCount":0,"pageInfo":{"hasNextPage":%s,"endCursor":"c%d"},"nodes":%s}`, next, i+1, nodes)
		}
		switch {
		case strings.Contains(req.Query, "pullRequests"):
			i := 0
			if a, ok := req.Variables["after"].(string); ok {
				fmt.Sscanf(a, "c%d", &i)
			}
			fmt.Fprintf(w, `{"data":{"repository":{"pullRequests":%s}}}`, page(f.prPages[i], i, len(f.prPages)))
		case strings.Contains(req.Query, "issues("):
			fmt.Fprintf(w, `{"data":{"repository":{"issues":%s}}}`, page(f.issues, 0, 1))
		default:
			fmt.Fprintf(w, `{"data":{"repository":%s}}`, f.meta)
		}
	}
}

func pr(created time.Time, draft bool, authorType string) string {
	author := "null"
	if authorType != "" {
		author = fmt.Sprintf(`{"login":"someone","__typename":%q}`, authorType)
	}
	return fmt.Sprintf(`{"number":1,"createdAt":%q,"isDraft":%t,"author":%s}`,
		created.Format(time.RFC3339), draft, author)
}

func prBy(created time.Time, login string) string {
	return fmt.Sprintf(`{"number":1,"createdAt":%q,"isDraft":false,"author":{"login":%q,"__typename":"Bot"}}`,
		created.Format(time.RFC3339), login)
}

func collect(t *testing.T, f *fakeGitHub) (RepoResult, error) {
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	return collectRepo(context.Background(), &ghClient{token: "tok", url: srv.URL}, "o", "r", now)
}

func TestCollectSplitsDraftsAndBots(t *testing.T) {
	f := &fakeGitHub{
		meta: `{"defaultBranchRef":{"name":"main"},"latestRelease":{"tagName":"v1.2.3","publishedAt":"` + ago(40).Format(time.RFC3339) + `"}}`,
		prPages: []string{"[" + strings.Join([]string{
			pr(ago(5), false, "User"),  // ready, human
			pr(ago(50), false, "User"), // ready, human
			pr(ago(200), true, "User"), // human draft
			pr(ago(3), false, "Bot"),   // bot
			pr(ago(4), true, "Bot"),    // bot draft: counts as bot, not draft
			pr(ago(500), false, ""),    // deleted author: human
		}, ",") + "]"},
		issues: "[" + strings.Join([]string{pr(ago(10), false, "User"), pr(ago(1000), false, "Bot")}, ",") + "]",
	}
	r, err := collect(t, f)
	if err != nil {
		t.Fatal(err)
	}
	if r.DefaultBranch != "main" {
		t.Errorf("default branch %q", r.DefaultBranch)
	}
	if r.PRs.Count != 3 || r.DraftPRs.Count != 1 || r.BotPRs.Count != 2 {
		t.Errorf("ready/draft/bot = %d/%d/%d, want 3/1/2", r.PRs.Count, r.DraftPRs.Count, r.BotPRs.Count)
	}
	if *r.PRs.OldestAge != 500 {
		t.Errorf("oldest ready PR %v, want 500", *r.PRs.OldestAge)
	}
	if r.Issues.Count != 2 {
		t.Errorf("issues %d, want 2 (bot-authored issues still count)", r.Issues.Count)
	}
	if r.LastRelease == nil || r.LastRelease.Tag != "v1.2.3" || r.LastRelease.AgeDays != 40 {
		t.Errorf("release %+v", r.LastRelease)
	}
}

func TestCollectBotAuthors(t *testing.T) {
	f := &fakeGitHub{
		meta: `{"defaultBranchRef":null,"latestRelease":null}`,
		prPages: []string{"[" + strings.Join([]string{
			prBy(ago(1), "dependabot"), prBy(ago(2), "dependabot"), prBy(ago(3), "renovate"),
			pr(ago(4), false, "User"),
		}, ",") + "]"},
		issues: "[]",
	}
	r, err := collect(t, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.BotAuthors) != 2 || r.BotAuthors["dependabot"] != 2 || r.BotAuthors["renovate"] != 1 {
		t.Errorf("bot authors %v", r.BotAuthors)
	}
	if r.BotPRs.Count != 3 {
		t.Errorf("bot PR total %d, want 3", r.BotPRs.Count)
	}
}

func TestCollectNoReleaseAndNoPRs(t *testing.T) {
	f := &fakeGitHub{meta: `{"defaultBranchRef":null,"latestRelease":null}`, prPages: []string{"[]"}, issues: "[]"}
	r, err := collect(t, f)
	if err != nil {
		t.Fatal(err)
	}
	if r.LastRelease != nil {
		t.Errorf("no release should be null, got %+v", r.LastRelease)
	}
	if r.PRs.Count != 0 || r.PRs.MedianAge != nil {
		t.Errorf("empty PRs: %+v", r.PRs)
	}
	b, _ := json.Marshal(r)
	if !strings.Contains(string(b), `"last_release":null`) {
		t.Errorf("last_release must serialize as null: %s", b)
	}
}

func TestCollectPaginates(t *testing.T) {
	f := &fakeGitHub{
		meta:    `{"defaultBranchRef":{"name":"main"},"latestRelease":null}`,
		prPages: []string{"[" + pr(ago(1), false, "User") + "]", "[" + pr(ago(2), false, "User") + "]", "[" + pr(ago(3), false, "User") + "]"},
		issues:  "[]",
	}
	r, err := collect(t, f)
	if err != nil {
		t.Fatal(err)
	}
	if r.PRs.Count != 3 {
		t.Errorf("got %d PRs across 3 pages, want 3", r.PRs.Count)
	}
}

func TestCollectGraphQLError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":null,"errors":[{"message":"Could not resolve to a Repository"}]}`)
	}))
	defer srv.Close()
	_, err := collectRepo(context.Background(), &ghClient{token: "tok", url: srv.URL}, "o", "missing", now)
	if err == nil || !strings.Contains(err.Error(), "Could not resolve") {
		t.Fatalf("want GraphQL error surfaced, got %v", err)
	}
}

func TestCollectHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "rate limited", http.StatusForbidden)
	}))
	defer srv.Close()
	_, err := collectRepo(context.Background(), &ghClient{token: "tok", url: srv.URL}, "o", "r", now)
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("want HTTP status in error, got %v", err)
	}
}

func TestIsExporterName(t *testing.T) {
	yes := []string{"postgres_exporter", "yet-another-cloudwatch-exporter", "Foo_Exporter"}
	no := []string{"node-exporter-textfile-collector-scripts", "exporter", "exporter-toolkit", "snmp", "my_exporter_helper"}
	for _, n := range yes {
		if !isExporterName(n) {
			t.Errorf("%s should match", n)
		}
	}
	for _, n := range no {
		if isExporterName(n) {
			t.Errorf("%s should not match", n)
		}
	}
}

func TestDecide(t *testing.T) {
	repos := []OrgRepo{
		{Owner: "o", Name: "a_exporter"},
		{Owner: "o", Name: "old_exporter", Archived: true},
		{Owner: "o", Name: "forked_exporter", Fork: true},
		{Owner: "o", Name: "false_exporter"}, // excluded by config
		{Owner: "o", Name: "snmp"},           // included by config
		{Owner: "o", Name: "tool"},
		{Owner: "o", Name: "mine_thing"},
		{Owner: "o", Name: "old2_exporter", Archived: true}, // include overrides archived
	}
	got := map[string]Decision{}
	for _, d := range decide(repos, []string{"O/snmp", "o/old2_exporter"}, []string{"o/false_exporter"}, []string{"o/mine_thing"}) {
		got[d.Name] = d
	}
	want := map[string]bool{"a_exporter": true, "old_exporter": false, "forked_exporter": false,
		"false_exporter": false, "snmp": true, "tool": false, "mine_thing": true, "old2_exporter": true}
	for name, inc := range want {
		if got[name].Included != inc {
			t.Errorf("%s: included=%v (%s), want %v", name, got[name].Included, got[name].Reason, inc)
		}
		if got[name].Reason == "" {
			t.Errorf("%s: missing reason", name)
		}
	}
}

func TestExtraRepos(t *testing.T) {
	ds := []Decision{{OrgRepo: OrgRepo{Owner: "o", Name: "a"}}}
	got := extraRepos(ds, []string{"o/A", "x/y"}, []string{"x/y", "z/w"})
	if len(got) != 2 || got[0] != "x/y" || got[1] != "z/w" {
		t.Errorf("extras %v, want [x/y z/w]", got)
	}
}

func TestDiffRepos(t *testing.T) {
	added, dropped := diffRepos([]string{"a", "b"}, []string{"b", "c"})
	if len(added) != 1 || added[0] != "c" || len(dropped) != 1 || dropped[0] != "a" {
		t.Errorf("added %v dropped %v", added, dropped)
	}
}

func TestListOrgReposPaginates(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Variables map[string]any }
		json.NewDecoder(r.Body).Decode(&req)
		if req.Variables["after"] == nil {
			fmt.Fprint(w, `{"data":{"organization":{"repositories":{"pageInfo":{"hasNextPage":true,"endCursor":"x"},"nodes":[{"name":"a_exporter","isArchived":false,"isFork":false,"primaryLanguage":{"name":"Go"}}]}}}}`)
			return
		}
		fmt.Fprint(w, `{"data":{"organization":{"repositories":{"pageInfo":{"hasNextPage":false},"nodes":[{"name":"b","isArchived":true,"isFork":true,"primaryLanguage":null}]}}}}`)
	}))
	defer srv.Close()
	got, err := listOrgRepos(context.Background(), &ghClient{token: "t", url: srv.URL}, "o")
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v", got, err)
	}
	if got[0].Language != "Go" || !got[1].Archived || !got[1].Fork {
		t.Errorf("fields not mapped: %+v", got)
	}
}
