package tracking

import (
	"time"

	"github.com/contribyard/shipit/internal/project"
)

type InboxID string

func (id InboxID) Valid() bool { return validID(string(id)) }

type InboxKind string

const (
	InboxDecision           InboxKind = "decision"
	InboxShapingHandoff     InboxKind = "shaping_handoff"
	InboxFindings           InboxKind = "findings"
	InboxInterruptedRun     InboxKind = "interrupted_run"
	InboxIntegrationFailure InboxKind = "integration_failure"
	InboxMissedTAD          InboxKind = "missed_tad"
	InboxDefect             InboxKind = "defect"
	InboxNotification       InboxKind = "notification"
)

type InboxArtifactRef struct {
	ID      ArtifactID `json:"id"`
	Version uint64     `json:"version"`
}

type InboxDraft struct {
	Kind       InboxKind          `json:"kind"`
	Message    string             `json:"message"`
	Provenance Provenance         `json:"provenance"`
	TaskID     TaskID             `json:"task_id,omitempty"`
	ActionHint string             `json:"action_hint,omitempty"`
	Artifacts  []InboxArtifactRef `json:"artifacts,omitempty"`
}

type InboxDisposition string

const (
	InboxAcknowledged InboxDisposition = "acknowledged"
	InboxDismissed    InboxDisposition = "dismissed"
)

type InboxResolutionInput struct {
	Actor       string           `json:"actor"`
	Disposition InboxDisposition `json:"disposition"`
	Note        string           `json:"note,omitempty"`
}

type InboxRead struct {
	Actor    string    `json:"actor"`
	At       time.Time `json:"at"`
	Revision uint64    `json:"revision"`
}

type InboxResolution struct {
	InboxResolutionInput
	At       time.Time `json:"at"`
	Revision uint64    `json:"revision"`
}

type InboxEntry struct {
	ID        InboxID    `json:"id"`
	ProjectID project.ID `json:"project_id"`
	InboxDraft
	Revision   uint64           `json:"revision"`
	CreatedAt  time.Time        `json:"created_at"`
	UpdatedAt  time.Time        `json:"updated_at"`
	Read       *InboxRead       `json:"read,omitempty"`
	Resolution *InboxResolution `json:"resolution,omitempty"`
}

type InboxEvent struct {
	Kind      string     `json:"kind"`
	ProjectID project.ID `json:"project_id"`
	EntryID   InboxID    `json:"entry_id"`
	TaskID    TaskID     `json:"task_id,omitempty"`
	Revision  uint64     `json:"revision"`
	At        time.Time  `json:"at"`
}

type InboxFilter struct {
	Unread     bool `json:"unread"`
	Unresolved bool `json:"unresolved"`
}

func (l *Local) CreateInboxEntry(owner project.ID, draft InboxDraft) (InboxEntry, error) {
	return InboxEntry{}, ErrInvalid
}

func (l *Local) GetInboxEntry(owner project.ID, id InboxID) (InboxEntry, error) {
	return InboxEntry{}, ErrInvalid
}

func (l *Local) ListInboxEntries(owner project.ID, filter InboxFilter, request PageRequest) (Page[InboxEntry], error) {
	return Page[InboxEntry]{}, ErrInvalid
}

func (l *Local) AcknowledgeInboxEntry(owner project.ID, id InboxID, expectedRevision uint64, actor string) (InboxEntry, error) {
	return InboxEntry{}, ErrInvalid
}

func (l *Local) ResolveInboxEntry(owner project.ID, id InboxID, expectedRevision uint64, resolution InboxResolutionInput) (InboxEntry, error) {
	return InboxEntry{}, ErrInvalid
}
