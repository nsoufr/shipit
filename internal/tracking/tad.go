package tracking

import (
	"slices"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
)

type TADSource struct {
	ReleasePlan     PlanVersion      `json:"release_plan,omitzero"`
	ReleaseDecision uint64           `json:"release_decision,omitempty"`
	PRSource        string           `json:"pr_source,omitempty"`
	QARun           RunID            `json:"qa_run,omitempty"`
	QAReport        InboxArtifactRef `json:"qa_report,omitzero"`
}

func (s TADSource) Valid() bool {
	if s.ReleasePlan != (PlanVersion{}) {
		return s.ReleasePlan.Valid() && s.ReleaseDecision > 0 && s.PRSource == "" && s.QARun == "" && s.QAReport == (InboxArtifactRef{})
	}
	return s.ReleaseDecision == 0 && (s.PRSource == "" || project.ID(s.PRSource).Valid()) &&
		(s.QARun == "" && s.QAReport == (InboxArtifactRef{}) || s.QARun.Valid() && s.QAReport.ID.Valid() && s.QAReport.Version > 0)
}

type TADPlanInput struct {
	Actor        string     `json:"actor"`
	Source       TADSource  `json:"source"`
	Instructions string     `json:"instructions"`
	Environment  string     `json:"environment"`
	Capability   string     `json:"capability"`
	Offsets      []int64    `json:"offsets_seconds,omitempty"`
	Checks       []TADCheck `json:"checks,omitzero"`
}

func (p TADPlanInput) Valid() bool {
	return ValidInboxActor(p.Actor) && p.Source.Valid() && config.ValidTADOffsets(p.Offsets) &&
		validInboxText(p.Instructions, 2048, false) && validInboxText(p.Environment, 256, false) &&
		validInboxText(p.Capability, 256, false) && validTADChecks(p.Checks)
}

// Matches compares the exact plan input represented by a mutation receipt.
func (p TADPlanInput) Matches(other TADPlanInput) bool {
	return p.Actor == other.Actor && p.Source == other.Source && p.Instructions == other.Instructions &&
		p.Environment == other.Environment && p.Capability == other.Capability && slices.Equal(p.Offsets, other.Offsets) && slices.Equal(p.Checks, other.Checks)
}

type TADPlan struct {
	TADPlanInput
	ProjectID       project.ID `json:"project_id"`
	TaskID          TaskID     `json:"task_id"`
	Version         uint64     `json:"version"`
	TaskRevision    uint64     `json:"task_revision"`
	DecisionVersion uint64     `json:"decision_version"`
	HeadGeneration  uint64     `json:"head_generation"`
	PR              PRRevision `json:"pr,omitzero"`
	At              time.Time  `json:"published_at"`
}

func (p TADPlan) Valid() bool {
	return p.ProjectID.Valid() && p.TaskID.Valid() && p.Version > 0 && p.TaskRevision > 0 &&
		p.TADPlanInput.Valid() && p.Source != (TADSource{}) && p.PR.Valid() && validTADTime(p.At)
}

func (p TADPlan) matches(task Task, source TADSource) bool {
	return p.Source == source && p.matchesSubject(task.DecisionVersion, task.PRHeadRevision, task.PR)
}

func (p TADPlan) matchesSubject(decision, generation uint64, pr PRRevision) bool {
	// An internal plan approved during shaping can follow the initial Build PR.
	// A replacement head or newer human decision always needs fresh review.
	return p.DecisionVersion == decision && p.HeadGeneration == generation &&
		(p.PR == pr || p.Source.ReleaseDecision != 0 && p.PR == (PRRevision{}) && generation == 0)
}

func tadGaps(external bool, s TADSource, p TADPlan, environments []string) []string {
	gaps := make([]string, 0, 5)
	if external {
		if s.PRSource == "" {
			gaps = append(gaps, "Matching pinned PR context is unavailable.")
		}
		if s.QARun == "" {
			gaps = append(gaps, "Matching QA evidence is unavailable.")
		}
	} else if s.ReleaseDecision == 0 {
		gaps = append(gaps, "A released shaping plan is unavailable.")
	}
	if strings.TrimSpace(p.Instructions) == "" {
		gaps = append(gaps, "Reviewed monitoring instructions are missing.")
	}
	if strings.TrimSpace(p.Environment) == "" {
		gaps = append(gaps, "The monitoring environment is unspecified.")
	} else if !slices.Contains(environments, p.Environment) {
		gaps = append(gaps, "The approved deployment evidence does not cover the monitoring environment.")
	}
	if strings.TrimSpace(p.Capability) == "" {
		gaps = append(gaps, "The required monitoring capability is unspecified.")
	}
	return gaps
}

type TADState string

const (
	TADScheduled  TADState = "scheduled"
	TADSetupGap   TADState = "setup_gap"
	TADMissed     TADState = "missed"
	TADRequested  TADState = "run_requested"
	TADSkipped    TADState = "skipped"
	TADSuperseded TADState = "superseded"
	TADAttempted  TADState = "attempted"
)

type TADJob struct {
	Due          time.Time `json:"due_at"`
	Intent       time.Time `json:"intent_at"`
	State        TADState  `json:"state"`
	Revision     uint64    `json:"revision"`
	Decision     uint64    `json:"decision_version"`
	Run          RunID     `json:"run_id,omitempty"`
	Notice       InboxID   `json:"inbox_id,omitempty"`
	SupersededAt time.Time `json:"superseded_at,omitzero"`
}

func validTADSupersession(superseded bool, at, created time.Time) bool {
	return at.IsZero() || superseded && validTADTime(at) && !at.Before(created)
}

func (j TADJob) valid(created time.Time) bool {
	if !validTADTime(j.Due) || !validTADTime(j.Intent) || j.Revision == 0 ||
		!validTADSupersession(j.State == TADSuperseded, j.SupersededAt, created) ||
		j.Decision >= j.Revision || (j.Run != "") != (j.State == TADAttempted) || j.Notice != "" && !j.Notice.Valid() {
		return false
	}
	switch j.State {
	case TADSetupGap, TADScheduled:
		return j.Notice == ""
	case TADMissed:
		return j.Notice.Valid()
	case TADRequested, TADSkipped:
		return j.Decision > 0 && j.Notice == ""
	case TADAttempted:
		return j.Run.Valid() && j.Notice == ""
	case TADSuperseded:
		return j.Notice == ""
	default:
		return false
	}
}

type TADSchedule struct {
	ID           string          `json:"schedule_id"`
	Subject      DeliverySubject `json:"subject"`
	DeploymentID string          `json:"deployment_id"`
	Attempt      RunID           `json:"delivery_attempt"`
	PlanVersion  uint64          `json:"plan_version"`
	Source       TADSource       `json:"source"`
	Anchor       time.Time       `json:"anchor_at"`
	AnchorSource string          `json:"anchor_source"`
	ConfirmedAt  time.Time       `json:"task_confirmed_at"`
	CreatedAt    time.Time       `json:"created_at"`
	Offsets      []int64         `json:"offsets_seconds"`
	Gaps         []string        `json:"setup_gaps"`
	Jobs         []TADJob        `json:"jobs"`
}

func (s TADSchedule) Valid() bool {
	if !validID(s.ID) || !s.Subject.valid() || !s.Attempt.Valid() || !ValidProbeText(s.DeploymentID) ||
		!s.Source.Valid() || !validTADTime(s.Anchor) || !validTADTime(s.ConfirmedAt) ||
		!validTADTime(s.CreatedAt) || s.Anchor.After(s.ConfirmedAt) || s.ConfirmedAt.After(s.CreatedAt) ||
		(s.AnchorSource != "actual_deployment" && s.AnchorSource != "first_confirmed_observation") ||
		!config.ValidTADOffsets(s.Offsets) || len(s.Offsets) == 0 || len(s.Jobs) != len(s.Offsets) ||
		len(s.Gaps) > 5 || s.PlanVersion == 0 && len(s.Gaps) == 0 ||
		s.ID != tadScheduleID(s.Attempt, s.PlanVersion) {
		return false
	}
	for i, job := range s.Jobs {
		if !job.valid(s.CreatedAt) || !job.Due.Equal(s.Anchor.Add(time.Duration(s.Offsets[i])*time.Second)) ||
			len(s.Gaps) != 0 && job.State != TADSetupGap && job.State != TADSuperseded {
			return false
		}
	}
	return true
}

type TADView struct {
	ProjectID     project.ID   `json:"project_id"`
	TaskID        TaskID       `json:"task_id"`
	TaskRevision  uint64       `json:"task_revision"`
	PlanVersion   uint64       `json:"plan_version"`
	Source        TADSource    `json:"available_source"`
	Plan          *TADPlan     `json:"plan,omitempty"`
	Schedule      *TADSchedule `json:"schedule,omitempty"`
	BlockedReason string       `json:"blocked_reason,omitempty"`
	ExecutionGap  string       `json:"execution_gap,omitempty"`
	Attempts      []TADAttempt `json:"attempts,omitempty"`
}

func (v TADView) Valid() bool {
	if !v.ProjectID.Valid() || !v.TaskID.Valid() || v.TaskRevision == 0 || !v.Source.Valid() ||
		(v.Plan != nil && (!v.Plan.Valid() || v.Plan.ProjectID != v.ProjectID || v.Plan.TaskID != v.TaskID)) {
		return false
	}
	if v.Schedule == nil {
		return len(v.Attempts) == 0
	}
	if !v.Schedule.Valid() || v.Schedule.Subject.Owner != v.ProjectID || v.Schedule.Subject.Task != v.TaskID {
		return false
	}
	next := 0
	for i, job := range v.Schedule.Jobs {
		if job.State != TADAttempted {
			continue
		}
		if next >= len(v.Attempts) || !v.Attempts[next].valid() || !v.Attempts[next].matches(*v.Schedule, i+1) {
			return false
		}
		next++
	}
	return next == len(v.Attempts)
}

type TADAction string

const (
	TADRun        TADAction = "run"
	TADSkip       TADAction = "skip"
	TADReschedule TADAction = "reschedule"
)

type TADDecisionInput struct {
	Action   TADAction `json:"action"`
	Actor    string    `json:"actor"`
	Revision uint64    `json:"revision"`
	At       time.Time `json:"at,omitzero"`
}

func (d TADDecisionInput) Valid() bool {
	return d.Revision > 0 && ValidInboxActor(d.Actor) &&
		(d.At.IsZero() && slices.Contains([]TADAction{TADRun, TADSkip}, d.Action) ||
			validTADTime(d.At) && d.Action == TADReschedule)
}

type TADDecision struct {
	TADDecisionInput
	ProjectID  project.ID `json:"project_id"`
	TaskID     TaskID     `json:"task_id"`
	ScheduleID string     `json:"schedule_id"`
	Window     int        `json:"window"`
	Version    uint64     `json:"version"`
	DecidedAt  time.Time  `json:"decided_at"`
	IntentAt   time.Time  `json:"intent_at,omitzero"`
	DueAt      time.Time  `json:"due_at"`
	InboxID    InboxID    `json:"inbox_id"`
}

func (d TADDecision) Valid() bool {
	return d.TADDecisionInput.Valid() && d.ProjectID.Valid() && d.TaskID.Valid() && validID(d.ScheduleID) &&
		d.Window >= 1 && d.Window <= 8 && d.Version > 0 && d.Version < d.Revision &&
		validTADTime(d.DecidedAt) && validTADTime(d.DueAt) && d.InboxID.Valid() &&
		(d.Action == TADRun && d.IntentAt.Equal(d.DecidedAt) ||
			d.Action == TADSkip && d.IntentAt.IsZero() ||
			d.Action == TADReschedule && d.IntentAt.Equal(d.At) && d.At.After(d.DecidedAt))
}

func ValidTADScheduleID(id string) bool { return validID(id) }

func validTADTime(at time.Time) bool { return validInboxTime(at) && at.Year() <= 9999 }

// UnmarshalTADTime checks precision before decoding a timestamp.
func UnmarshalTADTime(raw []byte, at *time.Time) error { return unmarshalInboxTime(raw, at) }
