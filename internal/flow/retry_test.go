package flow

import (
	"encoding/json"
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
	for _, field := range []string{`"retries":0`, `"backoff":"30s"`, `"timeout":"45m"`} {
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

func TestAutopilotTimeoutConfig(t *testing.T) {
	const bounds = "autopilot timeout must be a duration from 1m to 24h"
	for _, tc := range []struct {
		fields string
		valid  bool
		want   string
	}{
		{`"timeout":"1m"`, true, ""}, {`"timeout":"24h"`, true, ""}, {`"timeout":"1h30m"`, true, ""},
		{`"timeout":"59s"`, false, bounds}, {`"timeout":"24h1s"`, false, bounds}, {`"timeout":"-30m"`, false, bounds},
		{`"timeout":""`, false, bounds}, {`"timeout":"soon"`, false, bounds}, {`"timeout":"30"`, false, bounds},
		{`"timeout":30`, false, ""}, {`"timeout":null`, false, ""},
		{`"timeout":"30m","timeout":"45m"`, false, ""}, {`"Timeout":"30m"`, false, ""},
	} {
		t.Run(tc.fields, func(t *testing.T) {
			var d Definition
			body := `{"done":"ship","phases":[{"name":"ship","skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex",` + tc.fields + `}}]}`
			err := decode([]byte(body), &d)
			if (err == nil) != tc.valid || tc.want != "" && !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("valid=%v, decode returned %v", tc.valid, err)
			}
		})
	}
}

// Stored definitions and digests of flows without the field do not change.
func TestOmittedTimeoutLeavesTheDefinitionUnchanged(t *testing.T) {
	const body = `{"phases":[{"name":"ship","skills":{"inspect":"inspect/SKILL.md"},"autopilot":{"retries":2,"backoff":"30s","skill":"inspect","harness":"codex"}}],"done":"ship"}`
	var d Definition
	if err := decode([]byte(body), &d); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(d)
	if err != nil || string(got) != body {
		t.Fatalf("definition = %s, %v", got, err)
	}
}
