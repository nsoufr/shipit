// Package tracking defines the project and task operations shared by tracking backends.
package tracking

import (
	"errors"
	"time"

	"github.com/contribyard/shipit/internal/project"
)

var (
	ErrInvalid  = errors.New("invalid tracking input")
	ErrNotFound = errors.New("tracking record not found")
	ErrConflict = errors.New("tracking record conflict")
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

type Project struct {
	ID          project.ID `json:"id"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Revision    uint64     `json:"revision"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

type ProjectDraft struct {
	Name        string
	Description string
}

type Task struct {
	ID             TaskID     `json:"id"`
	ProjectID      project.ID `json:"project_id"`
	Title          string     `json:"title"`
	Description    string     `json:"description"`
	OriginalReport string     `json:"original_report"`
	Priority       Priority   `json:"priority"`
	Labels         []string   `json:"labels"`
	Revision       uint64     `json:"revision"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// NewTask sets the original report and initial description to the same text.
type NewTask struct {
	Title          string
	OriginalReport string
	Priority       Priority
	Labels         []string
}

// TaskDraft supplies every editable field of an existing task.
type TaskDraft struct {
	Title       string
	Description string
	Priority    Priority
	Labels      []string
}

// AuditEvent identifies an accepted mutation without copying task or project text.
type AuditEvent struct {
	Kind       string     `json:"kind"`
	ProjectID  project.ID `json:"project_id"`
	TaskID     TaskID     `json:"task_id,omitempty"`
	CommentID  CommentID  `json:"comment_id,omitempty"`
	ArtifactID ArtifactID `json:"artifact_id,omitempty"`
	Revision   uint64     `json:"revision,omitempty"`
	At         time.Time  `json:"at"`
}

// TrackingBackend exposes the common project, task and comment operations. Updates
// replace editable fields and require the current revision of the target.
type TrackingBackend interface {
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
