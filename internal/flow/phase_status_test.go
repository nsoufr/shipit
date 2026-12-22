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

func TestPhaseStatusStyles(t *testing.T) {
	var implicit Definition
	if err := decode([]byte(`{"phases":[{"name":"qa","status_styles":{"running":{"icon":"◷","color":"dim"}}}],"done":"qa"}`), &implicit); err != nil {
		t.Fatal(err)
	}
	if !implicit.AllowsStatus("qa", "complete") || implicit.AllowsStatus("qa", "approved_by_peers") {
		t.Fatal("styling running changed the default status set")
	}
	for _, tc := range []struct {
		styles string
		valid  bool
	}{
		{`{"approved_by_peers":{"icon":"✔","color":"success"},"merge_conflict":{"icon":"⚡","color":"failure"}}`, true},
		{`{"queued":{"color":"dim"},"complete":{"icon":"!"},"merge_conflict":{"color":"warning"}}`, true},
		{`{"failed":{"icon":"✕"}}`, false},
		{`{"queued":{}}`, false},
		{`{"queued":{"color":"blue"}}`, false},
		{`{"queued":{"icon":"  "}}`, false},
		{`{"queued":{"icon":" "}}`, false},
		{`{"queued":{"icon":"\u001b"}}`, false},
		{`{"queued":{"icon":"\u202e"}}`, false},
		{`{"queued":{"icon":"\u0301"}}`, false},
		{`{"queued":{"icon":"\u2800"}}`, false},
		{`{"queued":{"icon":"!!"}}`, false},
		{`{"queued":{"icon":"\n"}}`, false},
		{`{"queued":{"color":"success","icon":"✓"},"queued":{"icon":"?"}}`, false},
		{`{"queued":{"glyph":"✓"}}`, false},
	} {
		t.Run(tc.styles, func(t *testing.T) {
			var d Definition
			err := decode([]byte(`{"phases":[{"name":"qa","statuses":["queued","merge_conflict","approved_by_peers","complete"],"status_styles":`+tc.styles+`}],"done":"qa"}`), &d)
			if (err == nil) != tc.valid {
				t.Fatalf("valid = %t, error = %v", tc.valid, err)
			}
		})
	}
}
