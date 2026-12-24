package tracking

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	projectNamespace = "tracking.projects"
	auditNamespace   = "tracking"
)

// Local stores projects and tasks in the database owned by its caller.
type Local struct {
	db  *store.Store
	now func() time.Time
}

var _ TrackingBackend = (*Local)(nil)

// NewLocal uses an open store without taking ownership of it. A nil clock
// uses the system clock. A supplied clock must be safe for concurrent use.
func NewLocal(db *store.Store, clock func() time.Time) *Local {
	if clock == nil {
		clock = time.Now
	}
	return &Local{db: db, now: clock}
}

func (l *Local) CreateProject(id project.ID, draft ProjectDraft) (Project, error) {
	return l.createProject(id, draft, nil)
}

// CreateProjectWithFlow fixes the initial autopilot choices at creation.
func (l *Local) CreateProjectWithFlow(id project.ID, draft ProjectDraft, definition flow.Definition) (Project, error) {
	return l.createProject(id, draft, &definition)
}

func (l *Local) createProject(id project.ID, draft ProjectDraft, definition *flow.Definition) (Project, error) {
	if !id.Valid() || !draft.Valid() {
		return Project{}, ErrInvalid
	}
	at := l.now().UTC()
	record := projectRecord{
		Project:                     Project{ID: id, Name: draft.Name, Description: draft.Description, Revision: 1, CreatedAt: at, UpdatedAt: at},
		AutopilotDefaults:           definition == nil,
		RepositoryAutopilotDefaults: true,
	}
	event := AuditEvent{Kind: "project.created", ProjectID: id, Revision: record.Revision, At: at}
	if definition == nil {
		created, err := commit(l.db, projectNamespace, string(id), nil, record, event)
		return created.Project, err
	}
	projectWrite, _ := recordWrite(projectNamespace, string(id), record)
	audit, _ := json.Marshal(event)
	changes := []store.Change{projectWrite}
	events := []store.NewEvent{{Namespace: auditNamespace, Data: audit}}
	for _, phase := range definition.Phases {
		if phase.Autopilot != nil {
			change, event := recordWrite(autopilotNamespace, autopilotKey(id, phase.Name), AutopilotState{
				Enabled: phase.Autopilot.Default == "on", Revision: 1,
			})
			changes, events = append(changes, change), append(events, event)
		}
	}
	if err := l.db.WriteIf([]store.Condition{{Namespace: projectNamespace, Key: string(id)}}, changes, events); err != nil {
		return Project{}, cardWriteError(err)
	}
	return record.Project, nil
}

func (l *Local) GetProject(id project.ID) (Project, error) {
	record, _, err := l.readProject(id)
	return record, err
}

func (l *Local) readProject(id project.ID) (Project, []byte, error) {
	return readProject(l.db, id)
}

func readProject(db recordGetter, id project.ID) (Project, []byte, error) {
	record, raw, err := readProjectRecord(db, id)
	return record.Project, raw, err
}

func readProjectRecord(db recordGetter, id project.ID) (projectRecord, []byte, error) {
	if !id.Valid() {
		return projectRecord{}, nil, ErrInvalid
	}
	return read(db, projectNamespace, string(id), decodeProjectRecord)
}

func (l *Local) UpdateProject(id project.ID, expectedRevision uint64, draft ProjectDraft) (Project, error) {
	if !id.Valid() || expectedRevision == 0 || !validText(draft.Name, draft.Description) {
		return Project{}, ErrInvalid
	}
	record, previous, err := read(l.db, projectNamespace, string(id), decodeProjectRecord)
	if err != nil {
		return Project{}, err
	}
	if record.Revision != expectedRevision || record.Revision == math.MaxUint64 {
		return Project{}, ErrConflict
	}
	record.Name = draft.Name
	record.Description = draft.Description
	record.Revision++
	record.UpdatedAt = l.updatedAt(record.UpdatedAt)
	event := AuditEvent{Kind: "project.updated", ProjectID: id, Revision: record.Revision, At: record.UpdatedAt}
	updated, err := commit(l.db, projectNamespace, string(id), previous, record, event)
	return updated.Project, err
}

func (l *Local) CreateTask(owner project.ID, draft NewTask) (Task, error) {
	return l.createTask(owner, draft, Task{Phase: PhaseBacklog, Status: StatusQueued}, "task.created")
}

func (l *Local) createTask(owner project.ID, draft NewTask, record Task, kind string) (Task, error) {
	if !validTaskDraft(TaskDraft{Title: draft.Title, Description: draft.OriginalReport, Priority: draft.Priority, Labels: draft.Labels}) {
		return Task{}, ErrInvalid
	}
	if _, err := l.GetProject(owner); err != nil {
		return Task{}, err
	}
	record, event := newTaskRecord(owner, draft, record, kind, l.now().UTC())
	return commit(l.db, taskNamespace(owner), string(record.ID), nil, record, event)
}

func newTaskRecord(owner project.ID, draft NewTask, record Task, kind string, at time.Time) (Task, AuditEvent) {
	id := TaskID(newID())
	record.ID, record.ProjectID, record.Title = id, owner, draft.Title
	record.Description, record.OriginalReport = draft.OriginalReport, draft.OriginalReport
	record.Priority, record.Labels = withDefaultPriority(draft.Priority), slices.Clone(draft.Labels)
	record.Revision, record.CreatedAt, record.UpdatedAt = 1, at, at
	event := AuditEvent{Kind: kind, ProjectID: owner, TaskID: id, Revision: record.Revision, At: at,
		Phase: record.Phase, Status: record.Status, PR: record.PR, PRURL: record.PRURL}
	return record, event
}

func (l *Local) GetTask(owner project.ID, id TaskID) (Task, error) {
	task, _, err := l.readTask(owner, id)
	return task, err
}

func (l *Local) readTask(owner project.ID, id TaskID) (Task, []byte, error) {
	var task Task
	var raw []byte
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		task, raw, err = readTask(view, owner, id)
		return err
	})
	return task, raw, err
}

func readTask(db recordGetter, owner project.ID, id TaskID) (Task, []byte, error) {
	if !owner.Valid() || !id.Valid() {
		return Task{}, nil, ErrInvalid
	}
	return readStoredTask(db, owner, id, decodeTask)
}

func readStoredTask(db recordGetter, owner project.ID, id TaskID, decode func(string, string, []byte) (Task, error)) (Task, []byte, error) {
	task, raw, err := read(db, taskNamespace(owner), string(id), decode)
	if err == nil || err == ErrNotFound {
		if splitErr := validateSplitPublication(db, owner, id, task); splitErr != nil {
			return Task{}, nil, splitErr
		}
	}
	return task, raw, err
}

func (l *Local) UpdateTask(owner project.ID, id TaskID, expectedRevision uint64, draft TaskDraft) (Task, error) {
	if expectedRevision == 0 || !validTaskDraft(draft) || draft.PRURL != nil && !validPRURL(*draft.PRURL) {
		return Task{}, ErrInvalid
	}
	record, previous, err := l.readTask(owner, id)
	if err != nil {
		return Task{}, err
	}
	if record.Revision != expectedRevision || record.Revision == math.MaxUint64 {
		return Task{}, ErrConflict
	}
	record, event := l.updateTaskContent(record, draft)
	return commit(l.db, taskNamespace(owner), string(id), previous, record, event)
}

// updateTaskContent applies a complete draft to a task. An edit of a running
// card extends the proof that only content changed since its run started.
func (l *Local) updateTaskContent(record Task, draft TaskDraft) (Task, AuditEvent) {
	edits := record.RunContentEdits
	if record.FlowCard && record.Status == StatusRunning {
		if edits.Through != record.Revision {
			edits.From = record.Revision
		}
		edits.Through = record.Revision + 1
		record.RunContentEdits = edits
	}
	updated, event := l.editTaskContent(record, draft, "task.updated")
	if draft.PRURL != nil {
		event.PreviousPRURL, event.PRURL = updated.PRURL, *draft.PRURL
		updated.PRURL = *draft.PRURL
	}
	return updated, event
}

func (l *Local) updatedAt(previous time.Time) time.Time {
	now := l.now().UTC()
	if now.Before(previous) {
		return previous
	}
	return now
}

func taskNamespace(owner project.ID) string {
	return "tracking.tasks." + string(owner)
}

func validID(id string) bool {
	if len(id) != 32 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil && id == strings.ToLower(id)
}

func validText(title, body string) bool {
	return strings.TrimSpace(title) != "" && utf8.ValidString(title) && utf8.ValidString(body)
}

func validTaskDraft(draft TaskDraft) bool {
	if !validText(draft.Title, draft.Description) || draft.Priority > P4 {
		return false
	}
	seen := make(map[string]struct{}, len(draft.Labels))
	for _, label := range draft.Labels {
		if label == "" || label != strings.TrimSpace(label) || !utf8.ValidString(label) {
			return false
		}
		if _, exists := seen[label]; exists {
			return false
		}
		seen[label] = struct{}{}
	}
	return true
}

func withDefaultPriority(priority Priority) Priority {
	if priority == 0 {
		return P4
	}
	return priority
}

func validMetadata(revision uint64, created, updated time.Time) bool {
	return revision != 0 && !created.IsZero() && !updated.Before(created)
}

// Valid reports whether a materialized project satisfies the local tracking schema.
func (p Project) Valid() bool {
	return p.ID.Valid() && validText(p.Name, p.Description) &&
		validMetadata(p.Revision, p.CreatedAt, p.UpdatedAt)
}

func validPRURL(raw string) bool {
	if raw == "" {
		return true
	}
	if len(raw) > 2048 || !validPRIdentifier(raw) || strings.Contains(raw, "\\") {
		return false
	}
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.Path != "" && u.Path != "/" && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// Valid reports whether a materialized task satisfies the local tracking schema.
func (t Task) Valid() bool {
	return t.ProjectID.Valid() && t.ID.Valid() && utf8.ValidString(t.OriginalReport) &&
		t.Priority != 0 && validTaskDraft(TaskDraft{
		Title: t.Title, Description: t.Description, Priority: t.Priority, Labels: t.Labels,
	}) &&
		validMetadata(t.Revision, t.CreatedAt, t.UpdatedAt) &&
		(t.Revision != 1 || t.Description == t.OriginalReport && t.UpdatedAt.Equal(t.CreatedAt)) &&
		validPRURL(t.PRURL) && t.validWorkflow() && t.validSplitOrigin() && t.Retry.valid() && t.FailedRuns.Valid()
}

type projectRecord struct {
	Project
	AutopilotDefaults bool `json:"initialize_autopilot_defaults,omitempty"`
	// A legacy project row lacks this flag. The first accepted repository
	// flow uses it only for phases that have no persisted control.
	RepositoryAutopilotDefaults bool `json:"initialize_repository_autopilot_defaults,omitempty"`
}

func decodeProject(namespace, key string, value []byte) (Project, error) {
	record, err := decodeProjectRecord(namespace, key, value)
	return record.Project, err
}

func decodeProjectRecord(_ string, key string, value []byte) (projectRecord, error) {
	var record projectRecord
	if !hasCanonicalProjectID(value) || json.Unmarshal(value, &record) != nil || string(record.ID) != key || !record.Valid() {
		return projectRecord{}, store.ErrCorrupt
	}
	return record, nil
}

func hasCanonicalProjectID(value []byte) bool {
	// Inspect top-level names before the project decoder can fold them or
	// overwrite a prior ID. Other project members retain their decoding rules.
	decoder := jsontext.NewDecoder(bytes.NewReader(value), jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true))
	object, err := decoder.ReadToken()
	if err != nil || object.Kind() != '{' {
		return false
	}
	found := false
	for decoder.PeekKind() == '"' {
		member, err := decoder.ReadToken()
		if err != nil {
			return false
		}
		if name := member.String(); strings.EqualFold(name, "id") {
			if name != "id" || found {
				return false
			}
			found = true
		}
		if err := decoder.SkipValue(); err != nil {
			return false
		}
	}
	return found
}

func decodeTask(namespace, key string, value []byte) (Task, error) {
	// Require the canonical report member while allowing an empty report.
	// JSON v2 rejects duplicate names and matches struct fields by exact case.
	var record struct {
		Task
		OriginalReport *string        `json:"original_report"`
		Phase          jsontext.Value `json:"phase"`
		Status         jsontext.Value `json:"status"`
	}
	if jsonv2.Unmarshal(value, &record) != nil || record.OriginalReport == nil ||
		string(record.ID) != key || taskNamespace(record.ProjectID) != namespace {
		return Task{}, store.ErrCorrupt
	}
	// Legacy tasks predate both workflow fields. Either missing field in a
	// newer row, or an explicit null or empty value, fails validation.
	if record.Phase == nil && record.Status == nil {
		record.Task.Phase, record.Task.Status = PhaseBacklog, StatusQueued
	} else if jsonv2.Unmarshal(record.Phase, &record.Task.Phase) != nil ||
		jsonv2.Unmarshal(record.Status, &record.Task.Status) != nil {
		return Task{}, store.ErrCorrupt
	}
	record.Task.OriginalReport = *record.OriginalReport
	if !record.Task.Valid() {
		return Task{}, store.ErrCorrupt
	}
	return record.Task, nil
}

type recordGetter interface {
	Get(namespace, key string) ([]byte, error)
}

func read[T any](db recordGetter, namespace, key string, decode func(string, string, []byte) (T, error)) (T, []byte, error) {
	var zero T
	value, err := db.Get(namespace, key)
	if err != nil {
		return zero, nil, err
	}
	if value == nil {
		return zero, nil, ErrNotFound
	}
	record, err := decode(namespace, key, value)
	return record, value, err
}

func commit[T any](db *store.Store, namespace, key string, previous []byte, record T, event AuditEvent, conditions ...store.Condition) (T, error) {
	var zero T
	change, err := trackingChange(namespace, key, record)
	if err != nil {
		return zero, err
	}
	err = commitTracking(db,
		append(conditions, store.Condition{Namespace: namespace, Key: key, Expected: previous}),
		[]store.Change{change},
		event,
	)
	if err != nil {
		return zero, err
	}
	return record, nil
}

func trackingChange(namespace, key string, record any) (store.Change, error) {
	value, err := json.Marshal(record)
	if err != nil {
		return store.Change{}, ErrInvalid
	}
	return store.Change{Namespace: namespace, Key: key, Value: value}, nil
}

// recordWrite returns a record change and the event that journals it.
func recordWrite(namespace, key string, value any) (store.Change, store.NewEvent) {
	raw, _ := jsonv2.Marshal(value)
	return store.Change{Namespace: namespace, Key: key, Value: raw}, store.NewEvent{Namespace: namespace, Data: raw}
}

func commitTracking(db *store.Store, conditions []store.Condition, changes []store.Change, audit ...AuditEvent) error {
	changes, events, err := trackingBatch(changes, audit...)
	if err != nil {
		return err
	}
	return cardWriteError(db.WriteIf(conditions, changes, events))
}

func trackingBatch(changes []store.Change, audit ...AuditEvent) ([]store.Change, []store.NewEvent, error) {
	events := make([]store.NewEvent, 0, len(audit))
	for _, event := range audit {
		data, err := json.Marshal(event)
		if event.At.IsZero() || err != nil {
			return nil, nil, ErrInvalid
		}
		changes = dependencyPlacementWrites(changes, event)
		events = append(events, store.NewEvent{Namespace: auditNamespace, Data: data})
	}
	return changes, events, nil
}
