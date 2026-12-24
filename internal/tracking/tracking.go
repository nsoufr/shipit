// Package tracking defines the project and task operations shared by tracking backends.
package tracking

import (
	"errors"
	"time"

	"github.com/contribyard/shipit/internal/project"
)

var (
	ErrInvalid    = errors.New("invalid tracking input")
	ErrNotFound   = errors.New("tracking record not found")
	ErrConflict   = errors.New("tracking record conflict")
	ErrCycle      = errors.New("task relationships would form a cycle")
	ErrTransition = errors.New("invalid task workflow transition")
)

// Priority orders tasks from P1 (highest) to P4 (lowest and default).
type Priority uint8

const (
	P1 Priority = iota + 1
	P2
	P3
	P4
)

// TaskID is the stable identifier of a task. Local IDs use 128 random bits.
type TaskID string

// Valid reports whether id has the local task ID format.
func (id TaskID) Valid() bool { return validID(string(id)) }

type Project struct {
	ID          project.ID `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Revision    uint64     `json:"revision"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

type ProjectDraft struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// Valid reports whether the project name and description are acceptable.
func (draft ProjectDraft) Valid() bool { return validText(draft.Name, draft.Description) }

// AutopilotRetry is the consecutive process-failure count and next eligibility time.
type AutopilotRetry struct {
	Attempt   int       `json:"attempt"`
	Limit     int       `json:"limit"`
	NotBefore time.Time `json:"not_before"`
}

// RunCount records how many daemon runs a card's last retry series used
// out of its limit, kept when the daemon fails the card after process
// failures (Task 67). Any card move clears it.
type RunCount struct {
	Runs  int `json:"runs"`
	Limit int `json:"limit"`
}

func (r RunCount) Valid() bool {
	return r == (RunCount{}) || r.Runs > 0 && r.Runs <= r.Limit && r.Limit <= 11
}

func (r AutopilotRetry) valid() bool {
	return r == (AutopilotRetry{}) || r.Attempt > 0 && r.Attempt <= r.Limit && r.Limit <= 10 && !r.NotBefore.IsZero()
}

// runContentEdits proves that only content edits followed a running revision.
type runContentEdits struct {
	From    uint64 `json:"from"`
	Through uint64 `json:"through"`
}

type Task struct {
	RunContentEdits        runContentEdits `json:"run_content_edits,omitzero"`
	Retry                  AutopilotRetry  `json:"retry,omitzero"`
	FailedRuns             RunCount        `json:"failed_runs,omitzero"`
	PrerequisiteWait       string          `json:"prerequisite_wait,omitempty"`
	ID                     TaskID          `json:"id"`
	ProjectID              project.ID      `json:"project_id"`
	Title                  string          `json:"title"`
	Description            string          `json:"description"`
	OriginalReport         string          `json:"original_report"`
	Priority               Priority        `json:"priority"`
	Labels                 []string        `json:"labels"`
	PRURL                  string          `json:"pr_url,omitempty"`
	FlowCard               bool            `json:"flow_card,omitempty"`
	Phase                  Phase           `json:"phase"`
	Status                 Status          `json:"status"`
	Plan                   PlanVersion     `json:"plan,omitzero"`
	PR                     PRRevision      `json:"pr,omitzero"`
	PRHeadRevision         uint64          `json:"pr_head_revision,omitempty"`
	ExternalReview         bool            `json:"external_review,omitempty"`
	Stopped                bool            `json:"stopped,omitempty"`
	DecisionVersion        uint64          `json:"decision_version,omitempty"`
	BuildDecisionVersion   uint64          `json:"build_decision_version,omitempty"`
	InvestigationFailure   RunID           `json:"investigation_failure,omitempty"`
	LastInvestigationRetry RunID           `json:"last_investigation_retry,omitempty"`
	Split                  SplitOrigin     `json:"split,omitzero"`
	Delivery               DeliveryOutcome `json:"delivery,omitzero"`
	Revision               uint64          `json:"revision"`
	CreatedAt              time.Time       `json:"created_at"`
	UpdatedAt              time.Time       `json:"updated_at"`
}

// NewTask sets the original report and initial description to the same text.
type NewTask struct {
	Phase          Phase    `json:"phase,omitempty"`
	PRURL          string   `json:"pr_url,omitempty"`
	Title          string   `json:"title"`
	OriginalReport string   `json:"original_report"`
	Priority       Priority `json:"priority"`
	Labels         []string `json:"labels,omitzero"`
}

// TaskDraft supplies every editable field of an existing task.
type TaskDraft struct {
	// PRURL keeps the task's link when nil and clears it when empty.
	// omitempty would leave the empty link out too.
	PRURL       *string  `json:"pr_url,omitzero"`
	Title       string   `json:"title"`
	Description string   `json:"description"`
	Priority    Priority `json:"priority"`
	Labels      []string `json:"labels,omitzero"`
}

// AuditEvent identifies an accepted mutation and its explicit audit context.
type AuditEvent struct {
	PRURL            string         `json:"pr_url,omitempty"`
	PreviousPRURL    string         `json:"previous_pr_url,omitempty"`
	Kind             string         `json:"kind"`
	Actor            string         `json:"actor,omitempty"`
	RunID            RunID          `json:"run_id,omitempty"`
	Summary          string         `json:"summary,omitempty"`
	ReportedStatus   Status         `json:"reported_status,omitempty"`
	ProjectID        project.ID     `json:"project_id"`
	TaskID           TaskID         `json:"task_id,omitempty"`
	CommentID        CommentID      `json:"comment_id,omitempty"`
	ArtifactID       ArtifactID     `json:"artifact_id,omitempty"`
	PreviousParentID TaskID         `json:"previous_parent_id,omitempty"`
	ParentID         TaskID         `json:"parent_id,omitempty"`
	DependencyID     TaskID         `json:"dependency_id,omitempty"`
	Revision         uint64         `json:"revision,omitempty"`
	PreviousPhase    Phase          `json:"previous_phase,omitempty"`
	PreviousStatus   Status         `json:"previous_status,omitempty"`
	PreviousPR       PRRevision     `json:"previous_pr,omitzero"`
	Phase            Phase          `json:"phase,omitempty"`
	Status           Status         `json:"status,omitempty"`
	PR               PRRevision     `json:"pr,omitzero"`
	DecisionVersion  uint64         `json:"decision_version,omitempty"`
	DecisionAction   DecisionAction `json:"decision_action,omitempty"`
	At               time.Time      `json:"at"`
}

// TaskRelationships contains the immediate relationships of a task. DependencyIDs
// are its prerequisites. DependentIDs are the tasks that depend on it.
type TaskRelationships struct {
	ParentID      TaskID   `json:"parent_id,omitempty"`
	ChildIDs      []TaskID `json:"child_ids"`
	DependencyIDs []TaskID `json:"dependency_ids"`
	DependentIDs  []TaskID `json:"dependent_ids"`
}

// RelationshipBackend exposes project-scoped task graph operations. Requested
// states that already hold are no-ops. Parent changes otherwise require the
// expected parent (none for AttachTask) and return ErrConflict on mismatch.
// Edits that would create a completion cycle return ErrCycle.
type RelationshipBackend interface {
	AttachTask(projectID project.ID, child, parent TaskID) error
	DetachTask(projectID project.ID, child, expectedParent TaskID) error
	ReparentTask(projectID project.ID, child, expectedParent, newParent TaskID) error
	AddDependency(projectID project.ID, task, prerequisite TaskID) error
	RemoveDependency(projectID project.ID, task, prerequisite TaskID) error
	GetTaskRelationships(projectID project.ID, task TaskID) (TaskRelationships, error)
}

// TrackingBackend exposes the common project, task, comment and relationship
// operations. Content updates require the current revision of the target.
type TrackingBackend interface {
	RelationshipBackend

	CreateProject(id project.ID, draft ProjectDraft) (Project, error)
	GetProject(id project.ID) (Project, error)
	UpdateProject(id project.ID, expectedRevision uint64, draft ProjectDraft) (Project, error)
	ListProjects(page PageRequest) (Page[Project], error)

	CreateTask(projectID project.ID, draft NewTask) (Task, error)
	GetTask(projectID project.ID, id TaskID) (Task, error)
	UpdateTask(projectID project.ID, id TaskID, expectedRevision uint64, draft TaskDraft) (Task, error)
	ListTasks(projectID project.ID, page PageRequest) (Page[Task], error)

	AddComment(projectID project.ID, taskID TaskID, draft CommentDraft) (Comment, error)
	GetComment(projectID project.ID, taskID TaskID, id CommentID) (Comment, error)
	ListComments(projectID project.ID, taskID TaskID, page PageRequest) (Page[Comment], error)
}
