package main

import "testing"

func prWith(ci, decision, mergeable string, lines int, suites ...string) item {
	p := item{Mergeable: mergeable, ReviewDecision: decision, Additions: lines}
	p.Commits = &struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct{ State string } `json:"statusCheckRollup"`
				CheckSuites       struct {
					Nodes []struct {
						Conclusion string `json:"conclusion"`
					} `json:"nodes"`
				} `json:"checkSuites"`
			} `json:"commit"`
		} `json:"nodes"`
	}{Nodes: make([]struct {
		Commit struct {
			StatusCheckRollup *struct{ State string } `json:"statusCheckRollup"`
			CheckSuites       struct {
				Nodes []struct {
					Conclusion string `json:"conclusion"`
				} `json:"nodes"`
			} `json:"checkSuites"`
		} `json:"commit"`
	}, 1)}
	c := &p.Commits.Nodes[0].Commit
	if ci != "" {
		c.StatusCheckRollup = &struct{ State string }{ci}
	}
	for _, s := range suites {
		c.CheckSuites.Nodes = append(c.CheckSuites.Nodes, struct {
			Conclusion string `json:"conclusion"`
		}{s})
	}
	return p
}

func TestClassifyPR(t *testing.T) {
	draft := prWith("SUCCESS", "", "MERGEABLE", 5)
	draft.IsDraft = true
	tests := []struct {
		name string
		pr   item
		want string
	}{
		{"draft", draft, SecDraft},
		{"conflict", prWith("SUCCESS", "", "CONFLICTING", 5), SecRebase},
		{"held", prWith("", "", "MERGEABLE", 5, "ACTION_REQUIRED"), SecApprove},
		{"approved green", prWith("SUCCESS", "APPROVED", "MERGEABLE", 500), SecMerge},
		{"approved failing", prWith("FAILURE", "APPROVED", "MERGEABLE", 5), SecCI},
		{"changes requested", prWith("SUCCESS", "CHANGES_REQUESTED", "MERGEABLE", 5), SecAuthor},
		{"no ci", prWith("", "", "MERGEABLE", 5), SecCI},
		{"quick", prWith("SUCCESS", "", "MERGEABLE", 60), SecQuick},
		{"big", prWith("SUCCESS", "", "MERGEABLE", 61), SecReview},
		{"review required small", prWith("SUCCESS", "REVIEW_REQUIRED", "MERGEABLE", 5), SecReview},
	}
	for _, tt := range tests {
		if got := classifyPR(tt.pr); got != tt.want {
			t.Errorf("%s: got %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestTriagePRsActionable(t *testing.T) {
	tr := triagePRs([]item{
		prWith("SUCCESS", "", "MERGEABLE", 5),
		prWith("FAILURE", "", "MERGEABLE", 5),
		prWith("SUCCESS", "APPROVED", "MERGEABLE", 5),
	})
	if tr.Actionable != 2 || tr.Sections[SecCI] != 1 {
		t.Errorf("got %+v", tr)
	}
}
