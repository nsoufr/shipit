package flow

import (
	"fmt"
	"testing"
)

func TestPhaseStatusDefinition(t *testing.T) {
	for _, tc := range []struct {
		list  string
		valid bool
	}{
		{`["queued","em_revisao","complete"]`, true},
		{`["queued","complete"]`, false},
		{`["queued","em_revisao","complete","queued"]`, false},
		{`["em_revisao","complete"]`, false},
		{`["queued","em_revisao"]`, false},
		{`null`, false},
		{`[]`, false},
	} {
		t.Run(tc.list, func(t *testing.T) {
			var d Definition
			err := decode([]byte(`{"phases":[{"name":"qa","statuses":`+tc.list+`,"watchers":[{"script":"watch","interval":"10s","statuses":["em_revisao"]}]}],"done":"qa"}`), &d)
			if err == nil {
				err = d.Validate()
			}
			if (err == nil) != tc.valid {
				t.Fatalf("validation error = %v, want valid = %v", err, tc.valid)
			}
		})
	}
}

func TestPhaseStatusReservedNamesAndBounds(t *testing.T) {
	d := Definition{Phases: []Phase{{Name: "build", Statuses: []string{"queued", "complete"},
		Skills: map[string]string{"compile": "SKILL.md"}, Autopilot: &Autopilot{Skill: "compile", Harness: "codex", Default: "off"}}}, Done: "build"}
	if err := d.Validate(); err == nil {
		t.Fatal("disabled autopilot accepted without running and failed")
	}
	p := &d.Phases[0]
	p.Statuses = append(p.Statuses, "running", "failed")
	if err := d.Validate(); err == nil {
		t.Fatal("disabled autopilot accepted without blocked")
	}
	p.Statuses = append(p.Statuses, "blocked", "INVALID")
	if err := d.Validate(); err == nil {
		t.Fatal("invalid identifier accepted")
	}
	p.Statuses = p.Statuses[:5]
	for i := range 27 {
		p.Statuses = append(p.Statuses, fmt.Sprintf("status-%d", i))
	}
	if err := d.Validate(); err != nil {
		t.Fatal(err)
	}
	p.Statuses = append(p.Statuses, "one-too-many")
	if err := d.Validate(); err == nil {
		t.Fatal("accepted more than 32 statuses")
	}
}
