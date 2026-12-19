package tracking

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// MaxInboxArtifactRefs is the maximum number of pinned versions on one entry.
const MaxInboxArtifactRefs = 16

const inboxMessageLimit = 8192

// InboxID is a stable 128-bit identifier within a project.
type InboxID string

// Valid reports whether id has the inbox ID format.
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

// InboxArtifactRef identifies an exact artifact version of the associated task.
type InboxArtifactRef struct {
	ID      ArtifactID `json:"id"`
	Version uint64     `json:"version"`
}

// InboxDraft contains immutable display context and references.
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

// InboxEvent identifies a committed inbox mutation in the store audit log.
type InboxEvent struct {
	Kind      string     `json:"kind"`
	ProjectID project.ID `json:"project_id"`
	EntryID   InboxID    `json:"entry_id"`
	TaskID    TaskID     `json:"task_id,omitempty"`
	Revision  uint64     `json:"revision"`
	At        time.Time  `json:"at"`
}

// InboxFilter selects a current view. Enabled criteria are combined with AND.
type InboxFilter struct {
	Unread     bool `json:"unread"`
	Unresolved bool `json:"unresolved"`
}

// Matches reports whether an entry belongs in this filtered view.
func (f InboxFilter) Matches(entry InboxEntry) bool {
	return (!f.Unread || entry.Read == nil) && (!f.Unresolved || entry.Resolution == nil)
}

func inboxCursorScope(owner project.ID, filter InboxFilter) string {
	return inboxNamespace(owner) + "." + strconv.FormatBool(filter.Unread) + "." + strconv.FormatBool(filter.Unresolved)
}

// InboxPageBounds validates the scoped cursor and applies the default limit.
func InboxPageBounds(owner project.ID, filter InboxFilter, request PageRequest) (InboxID, int, error) {
	if !owner.Valid() {
		return "", 0, ErrInvalid
	}
	key, limit, err := pageBounds(inboxCursorScope(owner, filter), request, validID)
	return InboxID(key), limit, err
}

// CreateInboxEntry records immutable context with a new project-scoped ID.
func (l *Local) CreateInboxEntry(owner project.ID, draft InboxDraft) (InboxEntry, error) {
	return l.createInboxEntry(owner, InboxID(newID()), draft)
}

func (l *Local) createInboxEntry(owner project.ID, id InboxID, draft InboxDraft) (InboxEntry, error) {
	if len(draft.Artifacts) > MaxInboxArtifactRefs {
		return InboxEntry{}, ErrInvalid
	}
	draft.Artifacts = append([]InboxArtifactRef(nil), draft.Artifacts...)
	draft.Provenance = draft.Provenance.Normalized()
	if !draft.Valid() {
		return InboxEntry{}, ErrInvalid
	}
	conditions, err := l.inboxSubjectConditions(owner, draft)
	if err != nil {
		return InboxEntry{}, err
	}
	at := l.now().UTC()
	if !validInboxTime(at) {
		return InboxEntry{}, ErrInvalid
	}
	entry := InboxEntry{
		ID: id, ProjectID: owner, InboxDraft: draft,
		Revision: 1, CreatedAt: at, UpdatedAt: at,
	}
	conditions = append(conditions, store.Condition{Namespace: inboxNamespace(owner), Key: string(entry.ID)})
	return l.commitInbox(entry, conditions, "inbox.created")
}

// GetInboxEntry fetches a current entry without acknowledging it.
func (l *Local) GetInboxEntry(owner project.ID, id InboxID) (InboxEntry, error) {
	entry, _, err := l.readInboxEntry(owner, id)
	return entry, err
}

// ListInboxEntries filters current state in ascending ID order. A page
// examines at most MaxPageSize+1 rows. A continuation may follow a short or
// empty page. Keep paging until NextCursor is empty. Limits may change
// between pages, but the project and filter must match.
func (l *Local) ListInboxEntries(owner project.ID, filter InboxFilter, request PageRequest) (Page[InboxEntry], error) {
	namespace := inboxNamespace(owner)
	after, limit, err := InboxPageBounds(owner, filter, request)
	if err != nil {
		return Page[InboxEntry]{}, err
	}
	scanLimit := MaxPageSize + 1
	if filter == (InboxFilter{}) {
		scanLimit = limit + 1
	}
	rows, err := l.db.Scan(namespace, string(after), scanLimit)
	if err != nil {
		return Page[InboxEntry]{}, err
	}
	if _, err := l.GetProject(owner); err != nil {
		if len(rows) != 0 {
			err = inboxReferenceError(err)
		}
		return Page[InboxEntry]{}, err
	}
	page := Page[InboxEntry]{Items: make([]InboxEntry, 0, limit)}
	for i, row := range rows {
		entry, err := decodeInboxEntry(namespace, row.Key, row.Value)
		if err != nil {
			return Page[InboxEntry]{}, err
		}
		if _, err := l.inboxTaskConditions(owner, entry.InboxDraft); err != nil {
			return Page[InboxEntry]{}, inboxReferenceError(err)
		}
		matches := filter.Matches(entry)
		if i == MaxPageSize || matches && len(page.Items) == limit {
			page.NextCursor = inboxCursorScope(owner, filter) + ":" + rows[i-1].Key
			break
		}
		if matches {
			page.Items = append(page.Items, entry)
		}
	}
	return page, nil
}

// AcknowledgeInboxEntry records the first read at the expected revision.
// Repeating it at the current revision preserves the original reader and time.
func (l *Local) AcknowledgeInboxEntry(owner project.ID, id InboxID, expectedRevision uint64, actor string) (InboxEntry, error) {
	if !ValidInboxActor(actor) {
		return InboxEntry{}, ErrInvalid
	}
	return l.updateInbox(owner, id, expectedRevision, actor, nil)
}

// ResolveInboxEntry records one disposition at the expected revision. Repeating
// the same input at the current revision is a no-op. A different disposition
// input conflicts, and inbox resolution leaves task authorization independent.
func (l *Local) ResolveInboxEntry(owner project.ID, id InboxID, expectedRevision uint64, resolution InboxResolutionInput) (InboxEntry, error) {
	if !resolution.Valid() {
		return InboxEntry{}, ErrInvalid
	}
	return l.updateInbox(owner, id, expectedRevision, resolution.Actor, &resolution)
}

func (l *Local) updateInbox(owner project.ID, id InboxID, expectedRevision uint64, actor string, resolution *InboxResolutionInput) (InboxEntry, error) {
	if expectedRevision == 0 {
		return InboxEntry{}, ErrInvalid
	}
	entry, conditions, err := l.readInboxEntry(owner, id)
	if err != nil {
		return InboxEntry{}, err
	}
	if entry.Revision != expectedRevision {
		return InboxEntry{}, ErrConflict
	}
	switch {
	case resolution == nil && entry.Read != nil:
		return entry, nil
	case resolution != nil && entry.Resolution != nil:
		if entry.Resolution.InboxResolutionInput != *resolution {
			return InboxEntry{}, ErrConflict
		}
		return entry, nil
	}

	at := l.now().UTC()
	if !validInboxTime(at) {
		return InboxEntry{}, ErrInvalid
	}
	if at.Before(entry.UpdatedAt) {
		at = entry.UpdatedAt
	}
	entry.UpdatedAt = at
	entry.Revision++
	kind := "inbox.read"
	if resolution == nil {
		entry.Read = &InboxRead{Actor: actor, At: at, Revision: entry.Revision}
	} else {
		entry.Resolution = &InboxResolution{InboxResolutionInput: *resolution, At: at, Revision: entry.Revision}
		kind = "inbox.resolved"
	}
	return l.commitInbox(entry, conditions, kind)
}

func (l *Local) readInboxEntry(owner project.ID, id InboxID) (InboxEntry, []store.Condition, error) {
	if !owner.Valid() || !id.Valid() {
		return InboxEntry{}, nil, ErrInvalid
	}
	namespace, key := inboxNamespace(owner), string(id)
	entry, raw, err := read(l.db, namespace, key, decodeInboxEntry)
	if err != nil {
		return InboxEntry{}, nil, err
	}
	conditions, err := l.inboxSubjectConditions(owner, entry.InboxDraft)
	if err != nil {
		return InboxEntry{}, nil, inboxReferenceError(err)
	}
	return entry, append(conditions, store.Condition{Namespace: namespace, Key: key, Expected: raw}), nil
}

func (l *Local) inboxSubjectConditions(owner project.ID, draft InboxDraft) ([]store.Condition, error) {
	_, rawProject, err := l.readProject(owner)
	if err != nil {
		return nil, err
	}
	conditions, err := l.inboxTaskConditions(owner, draft)
	if err != nil {
		return nil, err
	}
	return append(conditions, store.Condition{Namespace: projectNamespace, Key: string(owner), Expected: rawProject}), nil
}

func (l *Local) inboxTaskConditions(owner project.ID, draft InboxDraft) ([]store.Condition, error) {
	if draft.TaskID == "" {
		return nil, nil
	}
	task := draft.TaskID
	_, rawTask, err := l.readTask(owner, task)
	if err != nil {
		return nil, err
	}
	conditions := []store.Condition{{Namespace: taskNamespace(owner), Key: string(task), Expected: rawTask}}
	for _, ref := range draft.Artifacts {
		head, rawHead, err := readArtifactHead(l.db, owner, task, ref.ID)
		if err != nil {
			return nil, err
		}
		if ref.Version > head {
			return nil, ErrNotFound
		}
		artifact, err := l.artifactVersionConditions(owner, task, ref.ID, ref.Version, rawHead)
		if err != nil {
			return nil, err
		}
		conditions = append(conditions, artifact...)
	}
	return conditions, nil
}

func inboxReferenceError(err error) error {
	if errors.Is(err, ErrNotFound) {
		return store.ErrCorrupt
	}
	return err
}

func (l *Local) commitInbox(entry InboxEntry, conditions []store.Condition, kind string) (InboxEntry, error) {
	change, event, err := inboxWrite(entry, kind)
	if err != nil {
		return InboxEntry{}, err
	}
	err = l.db.WriteFromView(func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		for _, condition := range conditions {
			err := db.CheckConditions([]store.Condition{condition})
			if err == nil {
				continue
			}
			if condition.Namespace != taskNamespace(entry.ProjectID) || !inboxTaskRunChanged(db, entry, condition) {
				return nil, nil, err
			}
		}
		return []store.Change{change}, []store.NewEvent{event}, nil
	})
	if err != nil {
		return InboxEntry{}, cardWriteError(err)
	}
	return entry, nil
}

// A skill starting or exiting in place preserves the task an inbox entry
// refers to. Keep the exact fences for edits to the subject or its evidence.
func inboxTaskRunChanged(db store.RecordView, entry InboxEntry, condition store.Condition) bool {
	// inboxTaskConditions only records successfully decoded task rows.
	before, _ := decodeTask(condition.Namespace, condition.Key, condition.Expected)
	current, _, err := readTask(db, entry.ProjectID, entry.TaskID)
	if err != nil || current.Revision <= before.Revision ||
		!slices.Equal(current.Labels, before.Labels) {
		return false
	}
	expected := cardPosition(before, before.Phase, current.Status, "", "", "", "", current.UpdatedAt).Task
	switch current.Status {
	case StatusRunning:
	case StatusFailed:
		// An ended series keeps only its run count, bounded by validation.
		expected.Retry, expected.FailedRuns = AutopilotRetry{}, current.FailedRuns
	case StatusQueued:
		// A scheduled retry advances the running card's series by one.
		// An explicit move clears it, so an ordinary queued card stays fenced.
		if before.Status != StatusRunning || current.Revision != before.Revision+1 ||
			current.Retry.Attempt != before.Retry.Attempt+1 {
			return false
		}
		expected.Retry = current.Retry
	default:
		return false
	}
	expected.Revision = current.Revision
	// The workflow writer can encode an absent label list as an empty array.
	expected.Labels = current.Labels
	return reflect.DeepEqual(current, expected)
}

func inboxWrite(entry InboxEntry, kind string) (store.Change, store.NewEvent, error) {
	event := InboxEvent{
		Kind: kind, ProjectID: entry.ProjectID, EntryID: entry.ID, TaskID: entry.TaskID,
		Revision: entry.Revision, At: entry.UpdatedAt,
	}
	value, valueErr := json.Marshal(entry)
	data, eventErr := json.Marshal(event)
	if valueErr != nil || eventErr != nil {
		return store.Change{}, store.NewEvent{}, ErrInvalid
	}
	return store.Change{Namespace: inboxNamespace(entry.ProjectID), Key: string(entry.ID), Value: value},
		store.NewEvent{Namespace: "inbox", Data: data}, nil
}

func inboxNamespace(owner project.ID) string {
	return "inbox.entries." + string(owner)
}

var inboxDecodeOptions = jsonv2.JoinOptions(
	jsonv2.RejectUnknownMembers(true),
	jsonv2.WithUnmarshalers(jsonv2.UnmarshalFunc(unmarshalInboxTime)),
)

func decodeInboxEntry(namespace, key string, value []byte) (InboxEntry, error) {
	entry, err := DecodeInboxEntry(value)
	if err != nil || string(entry.ID) != key || inboxNamespace(entry.ProjectID) != namespace {
		return InboxEntry{}, store.ErrCorrupt
	}
	return entry, nil
}

// DecodeInboxEntry validates an inbox JSON record, including lossless times
// and consistent action history. The caller checks the expected scope and ID.
func DecodeInboxEntry(value []byte) (InboxEntry, error) {
	var entry InboxEntry
	if jsonv2.Unmarshal(value, &entry, inboxDecodeOptions) != nil || !entry.valid() {
		return InboxEntry{}, store.ErrCorrupt
	}
	return entry, nil
}

func unmarshalInboxTime(value []byte, at *time.Time) error {
	var text string
	if err := jsonv2.Unmarshal(value, &text); err != nil {
		return err
	}
	// Decode string escapes before checking the digits that time.Time would
	// discard. Leave RFC 3339 syntax and timezone parsing to the usual decoder.
	_, fraction, _ := strings.Cut(text, ".")
	fractionEnd := strings.IndexAny(fraction, "Z+-")
	const nanosecondDigits = 9
	if fractionEnd > nanosecondDigits && strings.TrimRight(fraction[nanosecondDigits:fractionEnd], "0") != "" {
		return store.ErrCorrupt
	}
	return jsonv2.Unmarshal(value, at)
}

// Valid reports whether a draft with normalized provenance satisfies the inbox schema.
func (draft InboxDraft) Valid() bool {
	if !draft.Kind.valid() || !validInboxText(draft.Message, inboxMessageLimit, true) ||
		!validInboxText(draft.ActionHint, 1024, false) || !draft.Provenance.Valid() ||
		len(draft.Provenance.Reference) > 1024 || len(draft.Provenance.Author) > 256 ||
		(draft.TaskID == "" && len(draft.Artifacts) != 0) ||
		(draft.TaskID != "" && !draft.TaskID.Valid()) || len(draft.Artifacts) > MaxInboxArtifactRefs {
		return false
	}
	for i, ref := range draft.Artifacts {
		if !ref.ID.Valid() || ref.Version == 0 || slices.Contains(draft.Artifacts[:i], ref) {
			return false
		}
	}
	return true
}

func (kind InboxKind) valid() bool {
	switch kind {
	case InboxDecision, InboxShapingHandoff, InboxFindings, InboxInterruptedRun, InboxIntegrationFailure,
		InboxMissedTAD, InboxDefect, InboxNotification:
		return true
	default:
		return false
	}
}

// Valid reports whether a resolution input can be recorded on an entry.
func (resolution InboxResolutionInput) Valid() bool {
	return ValidInboxActor(resolution.Actor) &&
		(resolution.Disposition == InboxAcknowledged || resolution.Disposition == InboxDismissed) &&
		validInboxText(resolution.Note, 2048, false)
}

// ValidInboxActor checks a caller-supplied audit label.
func ValidInboxActor(actor string) bool {
	return validInboxText(actor, 256, true)
}

func validInboxText(value string, limit int, required bool) bool {
	return len(value) <= limit && utf8.ValidString(value) && (!required || strings.TrimSpace(value) != "")
}

func validInboxTime(at time.Time) bool {
	return at.Location() == time.UTC && !at.IsZero() && at.Year() >= 1
}

func (entry InboxEntry) valid() bool {
	if !entry.ID.Valid() || !entry.ProjectID.Valid() || !entry.InboxDraft.Valid() ||
		!validInboxTime(entry.CreatedAt) || !validInboxTime(entry.UpdatedAt) {
		return false
	}
	// Each action occupies one of the two slots after creation. A duplicate
	// or skipped revision leaves a required timestamp missing.
	times := [4]time.Time{1: entry.CreatedAt}
	revision := uint64(1)
	if read := entry.Read; read != nil {
		if read.Revision < 2 || read.Revision > 3 || !ValidInboxActor(read.Actor) {
			return false
		}
		times[read.Revision] = read.At
		revision++
	}
	if resolution := entry.Resolution; resolution != nil {
		if resolution.Revision < 2 || resolution.Revision > 3 || !resolution.InboxResolutionInput.Valid() {
			return false
		}
		times[resolution.Revision] = resolution.At
		revision++
	}
	if entry.Revision != revision {
		return false
	}
	for version := uint64(2); version <= revision; version++ {
		if !validInboxTime(times[version]) || times[version].Before(times[version-1]) {
			return false
		}
	}
	return entry.UpdatedAt.Equal(times[revision])
}
