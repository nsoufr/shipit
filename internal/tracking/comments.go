package tracking

import (
	"crypto/rand"
	"encoding/hex"
	jsonv2 "encoding/json/v2"
	"time"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// Provenance describes the supplied origin of a comment or artifact version.
type Provenance struct {
	Source    ProvenanceSource `json:"source"`
	Author    string           `json:"author,omitempty"`
	Reference string           `json:"reference,omitempty"`
}

type ProvenanceSource string

const (
	SourceUnknown  ProvenanceSource = "unknown"
	SourceHuman    ProvenanceSource = "human"
	SourceHarness  ProvenanceSource = "harness"
	SourceExternal ProvenanceSource = "external"
)

type CommentID string

type Comment struct {
	ID         CommentID  `json:"id"`
	ProjectID  project.ID `json:"project_id"`
	TaskID     TaskID     `json:"task_id"`
	Body       string     `json:"body"`
	Provenance Provenance `json:"provenance"`
	RecordedAt time.Time  `json:"recorded_at"`
}

type CommentDraft struct {
	Body       string     `json:"body"`
	Provenance Provenance `json:"provenance"`
}

func (l *Local) AddComment(owner project.ID, task TaskID, draft CommentDraft) (Comment, error) {
	provenance := draft.Provenance.Normalized()
	if !validText(draft.Body, "") || !provenance.Valid() {
		return Comment{}, ErrInvalid
	}
	if _, err := l.GetTask(owner, task); err != nil {
		return Comment{}, err
	}
	comment := Comment{
		ID: CommentID(newID()), ProjectID: owner, TaskID: task,
		Body: draft.Body, Provenance: provenance, RecordedAt: l.now().UTC(),
	}
	event := AuditEvent{Kind: "comment.added", ProjectID: owner, TaskID: task, CommentID: comment.ID, At: comment.RecordedAt}
	return commit(l.db, historyNamespace("comments", owner, task), string(comment.ID), nil, comment, event)
}

func (l *Local) GetComment(owner project.ID, task TaskID, id CommentID) (Comment, error) {
	if !validID(string(id)) {
		return Comment{}, ErrInvalid
	}
	if _, err := l.GetTask(owner, task); err != nil {
		return Comment{}, err
	}
	comment, _, err := read(l.db, historyNamespace("comments", owner, task), string(id), decodeComment)
	return comment, err
}

func (l *Local) ListComments(owner project.ID, task TaskID, request PageRequest) (Page[Comment], error) {
	if _, err := l.GetTask(owner, task); err != nil {
		return Page[Comment]{}, err
	}
	return list(l.db, historyNamespace("comments", owner, task), request, validID, decodeComment)
}

// Normalized applies the default provenance source.
func (p Provenance) Normalized() Provenance {
	if p.Source == "" {
		p.Source = SourceUnknown
	}
	return p
}

// Valid reports whether provenance satisfies the tracking schema.
func (p Provenance) Valid() bool {
	switch p.Source {
	case SourceUnknown, SourceHuman, SourceHarness, SourceExternal:
		return utf8.ValidString(p.Author) && utf8.ValidString(p.Reference)
	default:
		return false
	}
}

func historyNamespace(collection string, owner project.ID, task TaskID) string {
	return "tracking." + collection + "." + string(owner) + "." + string(task)
}

func newID() string {
	var entropy [16]byte
	rand.Read(entropy[:])
	return hex.EncodeToString(entropy[:])
}

// Valid reports whether a materialized comment satisfies the tracking schema.
func (c Comment) Valid() bool {
	return c.ProjectID.Valid() && validID(string(c.TaskID)) && validID(string(c.ID)) &&
		validText(c.Body, "") && c.Provenance.Valid() && !c.RecordedAt.IsZero()
}

func decodeComment(namespace, key string, value []byte) (Comment, error) {
	var comment Comment
	if jsonv2.Unmarshal(value, &comment, jsonv2.RejectUnknownMembers(true)) != nil ||
		!comment.Valid() || string(comment.ID) != key ||
		historyNamespace("comments", comment.ProjectID, comment.TaskID) != namespace {
		return Comment{}, store.ErrCorrupt
	}
	return comment, nil
}
