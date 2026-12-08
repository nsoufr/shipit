package scm

import (
	"strings"
	"testing"
)

func TestPRIntakeContextBounds(t *testing.T) {
	good := PullContext{Author: &Actor{ID: 7, Login: "contributor"}, Title: "Useful issue fix", Body: "Fixes #2.",
		Issues: []IssueSource{{ID: 9, Number: 2, Title: "Expected behavior", Body: "A valid sourced requirement"}, {Number: 3, Gap: "Issue context unavailable"}},
		Gaps:   []string{"Another source was missing."}}
	if !good.Valid() {
		t.Fatalf("valid available and unavailable source records rejected")
	}
	for _, bad := range []PullContext{
		{Title: strings.Repeat("a", PullContextTitleBytes+1)},
		{Body: strings.Repeat("a", PullContextBodyBytes+1)},
		{Body: string([]byte{0xff})},
		{Author: &Actor{Login: "missing-id"}},
		{Author: &Actor{ID: 7}},
		{Author: &Actor{ID: 7, Login: strings.Repeat("a", 101)}},
		{Issues: make([]IssueSource, PullContextIssueLimit+1)},
		{Issues: []IssueSource{{ID: 1, Number: 1}, {ID: 2, Number: 1}}},
		{Issues: []IssueSource{{ID: -1, Number: 1}}},
		{Issues: []IssueSource{{ID: 1, Number: 0}}},
		{Issues: []IssueSource{{Number: 1, Body: "Unavailable source fabricated from prose"}}},
		{Issues: []IssueSource{{Number: 1}}},
		{Issues: []IssueSource{{ID: 1, Number: 1, Body: strings.Repeat("a", PullContextIssueBodyBytes+1)}}},
		{Issues: []IssueSource{{ID: 1, Number: 1, Title: strings.Repeat("a", PullContextTitleBytes+1)}}},
		{Issues: []IssueSource{{ID: 1, Number: 1, Gap: strings.Repeat("a", 257)}}},
		{Gaps: make([]string, 7)},
		{Gaps: []string{""}},
		{Gaps: []string{strings.Repeat("a", 257)}},
	} {
		if bad.Valid() {
			t.Fatalf("unbounded or contradictory source payload accepted")
		}
	}
}
