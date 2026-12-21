package query

import "testing"

func TestSplitStateAndString(t *testing.T) {
	t.Parallel()
	cases := []struct {
		input      string
		wantState  string
		wantStatus string
		wantRest   string
	}{
		{
			input:      "assignee:me is:open",
			wantState:  "is:open",
			wantStatus: "is:open",
			wantRest:   "assignee:me",
		},
		{
			input:      "assignee:me",
			wantState:  "",
			wantStatus: "",
			wantRest:   "assignee:me",
		},
		{
			input:      "status:todo,done -category:backlog label:bug",
			wantState:  "status:todo,done -category:backlog",
			wantStatus: "status:todo,done -category:backlog",
			wantRest:   "label:bug",
		},
		{
			input:      "is:ready -is:blocked is:waiting is:unknown is:claimed -is:pending claimed:me -claimed:others priority:>=high",
			wantState:  "is:ready -is:blocked is:waiting is:unknown is:claimed -is:pending claimed:me -claimed:others",
			wantStatus: "",
			wantRest:   "priority:>=high",
		},
		{
			input:      "is:open,mine is:archived",
			wantState:  "is:open",
			wantStatus: "",
			wantRest:   "is:mine is:archived",
		},
		{
			input:      `is:open "hello world" text:"foo,bar" -label:wontfix`,
			wantState:  "is:open",
			wantStatus: "is:open",
			wantRest:   `"hello world" text:"foo,bar" -label:wontfix`,
		},
	}
	for _, tc := range cases {
		q, err := Parse(tc.input, Options{})
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.input, err)
		}
		state, statusOnly, rest := q.SplitState()
		if got := state.String(); got != tc.wantState {
			t.Errorf("SplitState(%q) state = %q, want %q", tc.input, got, tc.wantState)
		}
		if got := statusOnly.String(); got != tc.wantStatus {
			t.Errorf("SplitState(%q) statusOnly = %q, want %q", tc.input, got, tc.wantStatus)
		}
		if got := rest.String(); got != tc.wantRest {
			t.Errorf("SplitState(%q) rest = %q, want %q", tc.input, got, tc.wantRest)
		}
		// Ensure formatted rest round-trips cleanly through Parse.
		reparsed, err := Parse(rest.String(), Options{})
		if err != nil {
			t.Fatalf("reparse %q: %v", rest.String(), err)
		}
		if reparsed.String() != rest.String() {
			t.Errorf("round-trip %q -> %q", rest.String(), reparsed.String())
		}
	}
}
