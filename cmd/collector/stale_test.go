package main

import (
	"errors"
	"testing"
)

func TestStaleResultKeepsPreviousData(t *testing.T) {
	prev := &output{CollectedAt: ago(1), Repos: []RepoResult{
		{Owner: "o", Name: "ok", PRs: &Stats{Count: 3}, Queue: []QueueItem{{Number: 7}}},
		{Owner: "o", Name: "never", Error: "boom"},
	}}
	cause := errors.New("502")

	got := staleResult(prev, "o", "ok", cause)
	if got.PRs == nil || got.PRs.Count != 3 || len(got.Queue) != 1 || got.Error != "502" || !got.StaleSince.Equal(ago(1)) {
		t.Fatalf("got %+v", got)
	}

	// Failing again keeps the date of the last good collection.
	next := &output{CollectedAt: now, Repos: []RepoResult{got}}
	again := staleResult(next, "o", "ok", cause)
	if !again.StaleSince.Equal(ago(1)) || again.PRs.Count != 3 {
		t.Errorf("second failure: %+v", again)
	}

	for name, p := range map[string]*output{"never": prev, "new": prev, "ok": nil} {
		r := staleResult(p, "o", name, cause)
		if r.PRs != nil || r.StaleSince != nil || r.Error != "502" || r.Name != name {
			t.Errorf("%s without earlier data: %+v", name, r)
		}
	}
}
