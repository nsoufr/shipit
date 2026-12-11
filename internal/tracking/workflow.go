package tracking

import (
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
)

type Phase string

const (
	PhaseBacklog Phase = "backlog"
	PhaseShaping Phase = "shaping"
	PhaseBuild   Phase = "build"
	PhaseQA      Phase = "qa"
	PhaseShip    Phase = "ship"
	PhaseTAD     Phase = "tad"
)

type Status string

const (
	StatusQueued         Status = "queued"
	StatusRunning        Status = "running"
	StatusWaitingForUser Status = "waiting_for_user"
	StatusBlocked        Status = "blocked"
	StatusFailed         Status = "failed"
	StatusComplete       Status = "complete"
)

// PlanVersion identifies a reviewed artifact version within the task.
type PlanVersion struct {
	ArtifactID ArtifactID `json:"artifact_id"`
	Version    uint64     `json:"version"`
}

// PRRevision identifies a pull request and its exact head. Both values are
// opaque canonical identifiers supplied by the caller for this project.
type PRRevision struct {
	Identity string `json:"identity"`
	Revision string `json:"revision"`
}

func (l *Local) readWorkflowTask(owner project.ID, taskID TaskID, expectedRevision uint64) (Task, []byte, error) {
	if expectedRevision == 0 {
		return Task{}, nil, ErrInvalid
	}
	task, previous, err := l.readTask(owner, taskID)
	if err != nil {
		return Task{}, nil, err
	}
	if task.Revision != expectedRevision || task.Revision == math.MaxUint64 {
		return Task{}, nil, ErrConflict
	}
	return task, previous, nil
}

func workflowAudit(task Task, kind string) AuditEvent {
	return AuditEvent{
		Kind: kind, ProjectID: task.ProjectID, TaskID: task.ID,
		PreviousPhase: task.Phase, PreviousStatus: task.Status, PreviousPR: task.PR,
	}
}

// Valid reports whether the plan is absent or identifies an exact version.
func (p PlanVersion) Valid() bool {
	return p == (PlanVersion{}) || (validID(string(p.ArtifactID)) && p.Version != 0)
}

// Valid reports whether the PR is absent or carries a complete subject.
func (p PRRevision) Valid() bool {
	return p == (PRRevision{}) || (validPRIdentifier(p.Identity) && validPRIdentifier(p.Revision))
}

func validPRIdentifier(value string) bool {
	return value != "" && utf8.ValidString(value) && !strings.ContainsFunc(value, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func (t Task) validWorkflow() bool {
	if t.FlowCard {
		return flow.ValidName(string(t.Phase)) && t.Phase != "overview" && flow.ValidStatus(string(t.Status)) &&
			t.Plan.Valid() && t.PR.Valid() && t.DecisionVersion < t.Revision &&
			t.PRHeadRevision <= t.Revision && t.PRHeadRevision != 1 &&
			!t.Stopped && t.BuildDecisionVersion == 0 && t.InvestigationFailure == "" &&
			(t.LastInvestigationRetry == "" || t.LastInvestigationRetry.Valid() && t.DecisionVersion != 0 && !t.ExternalReview)
	}
	if t.Split != (SplitOrigin{}) && (t.ExternalReview || t.Phase == PhaseBacklog ||
		t.Revision == 1 && (t.Phase != PhaseShaping || t.Status != StatusWaitingForUser || t.PR != (PRRevision{}))) {
		return false
	}
	if !t.Plan.Valid() || !t.PR.Valid() || t.DecisionVersion >= t.Revision || t.PRHeadRevision > t.Revision || t.PRHeadRevision == 1 ||
		t.Stopped != (t.Status == StatusBlocked) || (t.Stopped && t.DecisionVersion == 0) {
		return false
	}
	if (t.InvestigationFailure != "") != (t.Phase == PhaseShaping && t.Status == StatusFailed) ||
		t.InvestigationFailure != "" && !t.InvestigationFailure.Valid() ||
		t.LastInvestigationRetry != "" && (!t.LastInvestigationRetry.Valid() || t.DecisionVersion == 0 || t.ExternalReview) {
		return false
	}
	hasPlan, hasPR := t.Plan != (PlanVersion{}), t.PR != (PRRevision{})
	buildActive := t.Phase == PhaseBuild && (t.Status == StatusQueued || t.Status == StatusRunning)
	if t.BuildDecisionVersion != 0 && (!buildActive || t.BuildDecisionVersion != t.DecisionVersion) {
		return false
	}
	if buildActive && t.BuildDecisionVersion == 0 && !hasPR {
		return false
	}
	if t.ExternalReview && (hasPlan || (t.Phase != PhaseQA && t.Phase != PhaseShip)) {
		return false
	}
	switch t.Phase {
	case PhaseBacklog:
		return !hasPlan && !hasPR && ((t.Status == StatusQueued && t.DecisionVersion == 0) || t.Stopped)
	case PhaseShaping:
		return !hasPlan && (t.Status == StatusQueued || t.Status == StatusRunning || t.Status == StatusWaitingForUser || t.Status == StatusFailed || t.Stopped)
	case PhaseBuild:
		return hasPlan && t.DecisionVersion != 0 && (t.Status == StatusQueued || t.Status == StatusRunning || t.Status == StatusFailed || t.Stopped)
	case PhaseQA:
		return hasPR && (t.ExternalReview || (hasPlan && t.DecisionVersion != 0)) &&
			(t.Status == StatusQueued || t.Status == StatusRunning || t.Status == StatusFailed || t.Stopped)
	case PhaseShip:
		// Only a Complete decision reaches Ship/complete. It keeps the
		// subjects selected when the user recorded it.
		if t.Status == StatusComplete {
			return !t.Stopped && t.DecisionVersion != 0
		}
		return hasPR && (t.ExternalReview || (hasPlan && t.DecisionVersion != 0)) && (t.Status == StatusWaitingForUser || t.Stopped)
	default:
		return false
	}
}
