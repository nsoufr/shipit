package todoist

import (
	"errors"
	"slices"
	"strings"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

var ErrUnsupported = errors.New("unsupported Todoist representation")

// ProjectionGap identifies a structural discrepancy in provider observations.
// It carries no task content and conveys no authority to repair it.
type ProjectionGap string

func (g ProjectionGap) Error() string { return "Todoist workflow projection: " + string(g) }

const (
	GapBinding           ProjectionGap = "invalid or ambiguous phase section binding"
	GapTask              ProjectionGap = "invalid task or project scope"
	GapCompletion        ProjectionGap = "task completed externally"
	GapDeleted           ProjectionGap = "task deleted externally"
	GapHierarchy         ProjectionGap = "unresolved or contradictory parent placement"
	GapPhase             ProjectionGap = "unmapped phase section"
	GapStatusMissing     ProjectionGap = "missing managed status label"
	GapStatusAmbiguous   ProjectionGap = "multiple managed status labels"
	GapStatusUnsupported ProjectionGap = "unknown managed status label"
)

var phaseNames = map[tracking.Phase]string{
	tracking.PhaseBacklog: "Backlog",
	tracking.PhaseShaping: "Shaping",
	tracking.PhaseBuild:   "Build",
	tracking.PhaseQA:      "QA",
	tracking.PhaseShip:    "Ship",
	tracking.PhaseTAD:     "TAD",
}

// PhaseSectionName supplies the display name used to provision a phase.
func PhaseSectionName(phase tracking.Phase) string {
	if name := phaseNames[phase]; name != "" {
		return name
	}
	if !flow.ValidName(string(phase)) || phase == "overview" {
		return ""
	}
	return string(phase)
}

const statusNamespace = "shipit-status-"

var statusLabels = map[tracking.Status]string{
	tracking.StatusQueued:         statusNamespace + "v1-queued",
	tracking.StatusRunning:        statusNamespace + "v1-running",
	tracking.StatusWaitingForUser: statusNamespace + "v1-waiting-for-user",
	tracking.StatusBlocked:        statusNamespace + "v1-blocked",
	tracking.StatusFailed:         statusNamespace + "v1-failed",
	tracking.StatusComplete:       statusNamespace + "v1-complete",
}

// Position describes workflow placement. An observed Position is only provider
// evidence, including when both its section and status marker are valid.
type Position struct {
	Phase  tracking.Phase
	Status tracking.Status
}

// PhaseSections is an immutable, project-scoped mapping by confirmed ID.
type PhaseSections struct {
	project ResourceID
	byID    map[ResourceID]tracking.Phase
	byPhase map[tracking.Phase]ResourceID
}

// BindSections verifies explicitly mapped IDs against observed active sections.
// Partial maps support staged provisioning and leave missing phases unmapped.
func BindSections(project ResourceID, binding map[tracking.Phase]ResourceID, observed []Section) (PhaseSections, error) {
	if !project.valid() || len(binding) == 0 {
		return PhaseSections{}, GapBinding
	}
	sections := make(map[ResourceID]Section, len(observed))
	for _, section := range observed {
		if sections[section.ID].ID != "" {
			return PhaseSections{}, GapBinding
		}
		sections[section.ID] = section
	}
	result := PhaseSections{
		project: project, byID: make(map[ResourceID]tracking.Phase, len(binding)),
		byPhase: make(map[tracking.Phase]ResourceID, len(binding)),
	}
	for phase, id := range binding {
		section := sections[id]
		name := PhaseSectionName(phase)
		if name == "" || !section.valid() || section.ProjectID != project || section.Archived ||
			section.Deleted || section.Name != name || result.byID[id] != "" {
			return PhaseSections{}, GapBinding
		}
		result.byID[id], result.byPhase[phase] = phase, id
	}
	return result, nil
}

const customStatusPrefix = statusNamespace + "v2-"

func statusLabel(status tracking.Status) string {
	if label := statusLabels[status]; label != "" {
		return label
	}
	if flow.ValidName(string(status)) {
		return customStatusPrefix + string(status)
	}
	return ""
}

func managedStatus(labels []string) (tracking.Status, error) {
	var found string
	for _, label := range labels {
		if strings.HasPrefix(strings.ToLower(label), statusNamespace) {
			if found != "" {
				return "", GapStatusAmbiguous
			}
			found = label
		}
	}
	if found == "" {
		return "", GapStatusMissing
	}
	for status, canonical := range statusLabels {
		if canonical == found {
			return status, nil
		}
	}
	if name, ok := strings.CutPrefix(found, customStatusPrefix); ok && flow.ValidName(name) && !flow.ValidStatus(name) {
		return tracking.Status(name), nil
	}
	return "", GapStatusUnsupported
}

// Observe decodes a position from a task and its observed immediate parent,
// when present. If the parent itself has no section the placement is unknown.
func (b PhaseSections) Observe(task Task, parent *Task) (Position, error) {
	section, err := b.placement(task, parent)
	if err != nil {
		return Position{}, err
	}
	phase := b.byID[section]
	if phase == "" {
		return Position{}, GapPhase
	}
	status, err := managedStatus(task.Labels)
	if err != nil {
		return Position{}, err
	}
	return Position{Phase: phase, Status: status}, nil
}

func (b PhaseSections) placement(task Task, parent *Task) (ResourceID, error) {
	if !task.valid() || task.ProjectID != b.project {
		return "", GapTask
	}
	if task.Deleted {
		return "", GapDeleted
	}
	if task.completed() {
		return "", GapCompletion
	}
	if task.ParentID == "" {
		return task.SectionID, nil
	}
	if parent == nil || !parent.valid() || parent.ID != task.ParentID || parent.ProjectID != b.project ||
		parent.ID == task.ID || parent.ParentID == task.ID || parent.completed() || parent.Deleted ||
		parent.SectionID == "" || (task.SectionID != "" && task.SectionID != parent.SectionID) {
		return "", GapHierarchy
	}
	return parent.SectionID, nil
}

// WorkflowPatch describes the minimum provider edits for a caller-authorized
// local position. An empty SectionID or nil Labels leaves that field alone.
type WorkflowPatch struct {
	SectionID ResourceID
	Labels    []string
}

// Project computes a patch from local intent and the latest observed resource.
// Caller reconciliation must guard the snapshot before applying the patch.
func (b PhaseSections) Project(task Task, parent *Task, desired Position) (WorkflowPatch, error) {
	desiredSection, desiredLabel := b.byPhase[desired.Phase], statusLabel(desired.Status)
	if desiredSection == "" || desiredLabel == "" {
		return WorkflowPatch{}, ErrInvalid
	}
	section, err := b.placement(task, parent)
	if err != nil {
		return WorkflowPatch{}, err
	}
	var patch WorkflowPatch
	if section != desiredSection {
		if task.ParentID != "" {
			return WorkflowPatch{}, ErrUnsupported
		}
		patch.SectionID = desiredSection
	}
	status, err := managedStatus(task.Labels)
	if err != nil && err != GapStatusMissing {
		return WorkflowPatch{}, err
	}
	if status != desired.Status {
		labels := slices.Clone(task.Labels)
		current := statusLabel(status)
		if index := slices.Index(labels, current); current != "" && index >= 0 {
			labels[index] = desiredLabel
		} else {
			labels = append(labels, desiredLabel)
		}
		patch.Labels = labels
	}
	return patch, nil
}
