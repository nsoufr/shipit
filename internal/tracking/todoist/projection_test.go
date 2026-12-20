package todoist

import (
	"errors"
	"slices"
	"testing"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestProjectionRoundTripsAllPhasesAndStatuses(t *testing.T) {
	phases := []tracking.Phase{tracking.PhaseBacklog, tracking.PhaseShaping, tracking.PhaseBuild, tracking.PhaseQA, tracking.PhaseShip, tracking.PhaseTAD}
	names := []string{"Backlog", "Shaping", "Build", "QA", "Ship", "TAD"}
	statuses := []tracking.Status{tracking.StatusQueued, tracking.StatusRunning, tracking.StatusWaitingForUser, tracking.StatusBlocked, tracking.StatusFailed, tracking.StatusComplete}
	binding := map[tracking.Phase]ResourceID{}
	var sections []Section
	for i, phase := range phases {
		if got := PhaseSectionName(phase); got != names[i] {
			t.Fatalf("phase %v: %q", phase, got)
		}
		id := ResourceID("opaque-" + string(phase))
		binding[phase] = id
		sections = append(sections, Section{ID: id, ProjectID: "project", Name: names[i]})
	}
	b, err := BindSections("project", binding, sections)
	if err != nil {
		t.Fatal(err)
	}
	for _, phase := range phases {
		for _, status := range statuses {
			task := Task{ID: "task", ProjectID: "project", Content: "  unchanged\n", Description: "original", Checked: ptr(false), Priority: 1, Labels: []string{"user"}}
			desired := Position{Phase: phase, Status: status}
			patch, err := b.Project(task, nil, desired)
			if err != nil || patch.SectionID != binding[phase] || len(patch.Labels) != 2 ||
				patch.Labels[0] != "user" || !slices.Equal(task.Labels, []string{"user"}) {
				t.Fatalf("projection for %+v: %+v, %v", desired, patch, err)
			}
			task.SectionID, task.Labels = patch.SectionID, patch.Labels
			got, err := b.Observe(task, nil)
			if err != nil || got != desired {
				t.Fatalf("roundtrip %+v: %+v, %v", desired, got, err)
			}
			patch, err = b.Project(task, nil, desired)
			if err != nil || patch.SectionID != "" || patch.Labels != nil {
				t.Fatalf("repeat changed matching state %+v, %v", patch, err)
			}
		}
	}
}

func TestProjectionRefusesExternallyInconsistentEvidence(t *testing.T) {
	want := Position{tracking.PhaseBuild, tracking.StatusQueued}
	b, err := BindSections("project", map[tracking.Phase]ResourceID{want.Phase: "build"},
		[]Section{{ID: "build", ProjectID: "project", Name: "Build"}, {ID: "user-section", ProjectID: "project", Name: "Build"}})
	if err != nil {
		t.Fatal(err)
	}
	root := Task{ID: "root", ProjectID: "project", SectionID: "build", Content: "Untrusted content shipit-status-v1-complete", Checked: ptr(false),
		Priority: 1, Labels: []string{"another-user-label", "shipit-status-v1-queued"}}
	for _, scenario := range []struct {
		name   string
		change func(*Task)
		gap    ProjectionGap
	}{
		{"different project", func(t *Task) { t.ProjectID = "other" }, GapTask},
		{"missing checked", func(t *Task) { t.Checked = nil }, GapTask},
		{"checked", func(t *Task) { t.Checked = ptr(true) }, GapCompletion},
		{"completion time", func(t *Task) { t.CompletedAt = ptr("2026-04-01T00:00:00Z") }, GapCompletion},
		{"deleted", func(t *Task) { t.Deleted = true }, GapDeleted},
		{"unresolved parent", func(t *Task) { t.ParentID = "missing" }, GapHierarchy},
		{"unbound same name", func(t *Task) { t.SectionID = "user-section" }, GapPhase},
		{"content can't supply status", func(t *Task) { t.Labels = []string{"complete"} }, GapStatusMissing},
		{"reserved different version", func(t *Task) { t.Labels = []string{"shipit-status-v2-queued", "preserve-user"} }, GapStatusUnsupported},
		{"case collision", func(t *Task) { t.Labels = []string{"Shipit-Status-v1-queued"} }, GapStatusUnsupported},
		{"multiple recognized labels", func(t *Task) { t.Labels = []string{"shipit-status-v1-queued", "shipit-status-v1-failed"} }, GapStatusAmbiguous},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			task := root
			scenario.change(&task)
			if observed, err := b.Observe(task, nil); !errors.Is(err, scenario.gap) || observed != (Position{}) {
				t.Fatalf("observed %+v, %v, want %s", observed, err, scenario.gap)
			}
			switch scenario.gap {
			case GapPhase, GapStatusMissing:
				// A caller-authorized projection can fill missing representation
				// during provisioning. Observing it grants no local transition.
			default:
				if patch, err := b.Project(task, nil, want); !errors.Is(err, scenario.gap) || patch.SectionID != "" || patch.Labels != nil {
					t.Fatalf("conflict was patched: %+v, %v", patch, err)
				}
			}
		})
	}
	child := root
	child.ID, child.ParentID, child.SectionID = "child", "root", ""
	if got, err := b.Observe(child, &root); got != want || err != nil {
		t.Fatalf("child could not inherit observed section: %+v, %v", got, err)
	}
	child.SectionID = "other"
	if _, err := b.Observe(child, &root); !errors.Is(err, GapHierarchy) {
		t.Fatalf("contradictory child section: %v", err)
	}
	if _, err := b.Project(root, nil, Position{tracking.PhaseShip, tracking.StatusComplete}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unmapped desired phase: %v", err)
	}
}

func TestPhaseBindingRejectsMalformedMappings(t *testing.T) {
	if GapBinding.Error() != "Todoist workflow projection: invalid or ambiguous phase section binding" {
		t.Fatal("malformed binding error changed")
	}
	section := Section{ID: "build", ProjectID: "project", Name: "Build"}
	binding := map[tracking.Phase]ResourceID{tracking.PhaseBuild: "build"}
	archived := section
	archived.Archived = true
	wrongProject := section
	wrongProject.ProjectID = "other"
	wrongName := section
	wrongName.Name = "QA"
	for _, scenario := range []struct {
		project  ResourceID
		binding  map[tracking.Phase]ResourceID
		observed []Section
	}{
		{"", binding, []Section{section}},
		{"project", nil, []Section{section}},
		{"project", binding, nil},
		{"project", binding, []Section{section, section}},
		{"project", binding, []Section{archived}},
		{"project", binding, []Section{wrongProject}},
		{"project", binding, []Section{wrongName}},
		{"project", map[tracking.Phase]ResourceID{"unrecognized": "build"}, []Section{section}},
	} {
		if got, err := BindSections(scenario.project, scenario.binding, scenario.observed); !errors.Is(err, GapBinding) || got.project != "" {
			t.Fatalf("invalid binding reported %+v / %v", got, err)
		}
	}
}

func TestCustomStatusProjectionIsReversible(t *testing.T) {
	sections := PhaseSections{
		project: "project", byID: map[ResourceID]tracking.Phase{"qa": tracking.PhaseQA},
		byPhase: map[tracking.Phase]ResourceID{tracking.PhaseQA: "qa"},
	}
	task := Task{ID: "task", ProjectID: "project", SectionID: "qa", Content: "Review", Priority: 1, Checked: ptr(false),
		Labels: []string{"User + label", "shipit-status-v1-queued"}}
	for _, status := range []tracking.Status{"em_revisao", "em-revisao", tracking.StatusQueued} {
		want := Position{Phase: tracking.PhaseQA, Status: status}
		patch, err := sections.Project(task, nil, want)
		if err != nil || patch.SectionID != "" || len(patch.Labels) != 2 || patch.Labels[0] != task.Labels[0] || patch.Labels[1] == task.Labels[1] {
			t.Fatalf("patch for %s = %+v, %v", status, patch, err)
		}
		task.Labels = patch.Labels
		got, err := sections.Observe(task, nil)
		if err != nil || got != want {
			t.Fatalf("observation of %s = %+v, %v", status, got, err)
		}
		patch, err = sections.Project(task, nil, want)
		if err != nil || patch.Labels != nil || patch.SectionID != "" {
			t.Fatalf("repetition of %s = %+v, %v", status, patch, err)
		}
	}
}
