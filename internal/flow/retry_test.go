package flow

import (
	"slices"
	"strings"
	"testing"
)

func TestAutopilotRetryConfig(t *testing.T) {
	for _, tc := range []struct {
		fields string
		valid  bool
	}{
		{`"retries":0,"backoff":"10s"`, true},
		{`"retries":10,"backoff":"1h"`, true},
		{`"retries":-1`, false}, {`"retries":11`, false}, {`"retries":1.5`, false},
		{`"retries":null`, false}, {`"retries":2,"retries":3`, false},
		{`"backoff":null`, false}, {`"backoff":"10s","backoff":"1m"`, false},
		{`"backoff":""`, false}, {`"backoff":"later"`, false}, {`"backoff":"9s"`, false}, {`"backoff":"61m"`, false},
		{`"retry":5`, false},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			var d Definition
			body := `{"done":"ship","phases":[{"name":"ship","skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex",` + tc.fields + `}}]}`
			if err := decode([]byte(body), &d); (err == nil) != tc.valid {
				t.Fatalf("valid=%v, decode returned %v", tc.valid, err)
			}
		})
	}
}

func TestRepositoryRetryPolicyChangesOnlyItsPhase(t *testing.T) {
	dir := t.TempDir()
	put(t, dir, "inspect/SKILL.md", "Synthetic inspect skill")
	base := `{"done":"ship","phases":[{"name":"triage","skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex"}},{"name":"ship"}]}`
	put(t, dir, RepositoryFile, base)
	accepted, err := ReadRepository(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"retries":0`, `"backoff":"30s"`} {
		put(t, dir, RepositoryFile, strings.Replace(base, `"harness":"codex"`, `"harness":"codex",`+field, 1))
		edited, err := ReadRepository(dir)
		if err != nil {
			t.Fatal(err)
		}
		if edited.Digest == accepted.Digest || !slices.Equal(accepted.ChangedPhases(edited), []string{"triage"}) {
			t.Fatalf("retry edit did not independently fence triage: %+v", edited)
		}
	}
}
