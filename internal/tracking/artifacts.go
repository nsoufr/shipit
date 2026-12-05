package tracking

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

type ArtifactID string

type ArtifactVersion struct {
	ID         ArtifactID `json:"id"`
	ProjectID  project.ID `json:"project_id"`
	TaskID     TaskID     `json:"task_id"`
	Version    uint64     `json:"version"`
	Title      string     `json:"title"`
	Provenance Provenance `json:"provenance"`
	RecordedAt time.Time  `json:"recorded_at"`
	Size       int64      `json:"size"`
	SHA256     string     `json:"sha256"`
}

type ArtifactDraft struct {
	Title      string
	Provenance Provenance
}

type artifactRecord struct {
	ArtifactVersion
	BlobID string `json:"blob_id"`
}

// Artifacts manages immutable versions of local task artifacts. Callers
// supply the same owned data directory each time they open the database.
type Artifacts struct {
	local   *Local
	dataDir string
}

// CreateArtifact records version 1 of a new artifact after storing its content.
func (a *Artifacts) CreateArtifact(owner project.ID, task TaskID, draft ArtifactDraft, body io.Reader) (ArtifactVersion, error) {
	provenance := draft.Provenance.normalized()
	if !validText(draft.Title, "") || !provenance.valid() || body == nil {
		return ArtifactVersion{}, ErrInvalid
	}
	if _, err := a.local.GetTask(owner, task); err != nil {
		return ArtifactVersion{}, err
	}
	record := artifactRecord{
		ArtifactVersion: ArtifactVersion{
			ID: ArtifactID(newID()), ProjectID: owner, TaskID: task, Version: 1,
			Title: draft.Title, Provenance: provenance, RecordedAt: a.local.now().UTC(),
		},
		BlobID: newID(),
	}
	if record.RecordedAt.IsZero() {
		return ArtifactVersion{}, ErrInvalid
	}
	if err := a.writeContent(&record, body); err != nil {
		return ArtifactVersion{}, err
	}
	return a.commitVersion(record, 0, "artifact.created")
}

// AppendArtifact creates the next immutable version. Simultaneous appends
// retry against the advancing head without rereading their input.
func (a *Artifacts) AppendArtifact(owner project.ID, task TaskID, id ArtifactID, draft ArtifactDraft, body io.Reader) (ArtifactVersion, error) {
	provenance := draft.Provenance.normalized()
	if !validText(draft.Title, "") || !provenance.valid() || body == nil {
		return ArtifactVersion{}, ErrInvalid
	}
	record := artifactRecord{
		ArtifactVersion: ArtifactVersion{ID: id, ProjectID: owner, TaskID: task, Title: draft.Title, Provenance: provenance},
		BlobID:          newID(),
	}
	var previous uint64
	for {
		head, err := a.latestVersion(owner, task, id)
		if err != nil {
			return ArtifactVersion{}, err
		}
		if head.Version <= previous {
			return ArtifactVersion{}, store.ErrCorrupt
		}
		if head.Version == math.MaxUint64 {
			return ArtifactVersion{}, ErrConflict
		}
		if previous == 0 {
			if err := a.writeContent(&record, body); err != nil {
				return ArtifactVersion{}, err
			}
		}
		record.Version = head.Version + 1
		record.RecordedAt = a.local.updatedAt(head.RecordedAt)
		version, err := a.commitVersion(record, head.Version, "artifact.version_added")
		if !errors.Is(err, ErrConflict) {
			return version, err
		}
		previous = head.Version
	}
}

// GetArtifactVersion looks up one exact version without opening its content.
func (a *Artifacts) GetArtifactVersion(owner project.ID, task TaskID, id ArtifactID, revision uint64) (ArtifactVersion, error) {
	record, err := a.getVersion(owner, task, id, revision)
	return record.ArtifactVersion, err
}

func (a *Artifacts) getVersion(owner project.ID, task TaskID, id ArtifactID, revision uint64) (artifactRecord, error) {
	if revision == 0 {
		return artifactRecord{}, ErrInvalid
	}
	head, err := a.readHead(owner, task, id)
	if err != nil {
		return artifactRecord{}, err
	}
	if revision > head {
		return artifactRecord{}, ErrNotFound
	}
	return a.readVersion(owner, task, id, revision)
}

// ListArtifacts lists the latest committed version of each artifact by ID.
func (a *Artifacts) ListArtifacts(owner project.ID, task TaskID, request PageRequest) (Page[ArtifactVersion], error) {
	if _, err := a.local.GetTask(owner, task); err != nil {
		return Page[ArtifactVersion]{}, err
	}
	return list(a.local.db, historyNamespace("artifacts", owner, task), request, validID,
		func(_ string, key string, value []byte) (ArtifactVersion, error) {
			id := ArtifactID(key)
			head, err := decodeHead("", key, value)
			if err != nil {
				return ArtifactVersion{}, err
			}
			record, err := a.readVersion(owner, task, id, head)
			return record.ArtifactVersion, err
		})
}

// ListArtifactVersions lists history oldest first by version number.
func (a *Artifacts) ListArtifactVersions(owner project.ID, task TaskID, id ArtifactID, request PageRequest) (Page[ArtifactVersion], error) {
	head, err := a.readHead(owner, task, id)
	if err != nil {
		return Page[ArtifactVersion]{}, err
	}
	return a.listCommittedVersions(artifactVersionNamespace(owner, task, id), head, request)
}

func (a *Artifacts) listCommittedVersions(namespace string, head uint64, request PageRequest) (Page[ArtifactVersion], error) {
	after, limit, err := pageBounds(namespace, request, validVersionKey)
	if err != nil {
		return Page[ArtifactVersion]{}, err
	}
	revision, _ := strconv.ParseUint(after, 16, 64)
	if revision >= head {
		return Page[ArtifactVersion]{Items: []ArtifactVersion{}}, nil
	}
	// An append commits its new head and row together. Rows at or below a
	// previously read head stay immutable while subsequent appends advance it.
	count := limit
	if remaining := head - revision; remaining <= MaxPageSize {
		count = min(limit, int(remaining))
	}
	rows, err := a.local.db.Scan(namespace, after, count)
	if err != nil {
		return Page[ArtifactVersion]{}, err
	}
	if len(rows) != count {
		return Page[ArtifactVersion]{}, store.ErrCorrupt
	}
	page := Page[ArtifactVersion]{Items: make([]ArtifactVersion, 0, count)}
	for _, row := range rows {
		revision++
		if row.Key != versionKey(revision) {
			return Page[ArtifactVersion]{}, store.ErrCorrupt
		}
		record, err := decodeVersion(namespace, row.Key, row.Value)
		if err != nil {
			return Page[ArtifactVersion]{}, err
		}
		page.Items = append(page.Items, record.ArtifactVersion)
	}
	if revision < head {
		page.NextCursor = namespace + ":" + versionKey(revision)
	}
	return page, nil
}

func (a *Artifacts) readHead(owner project.ID, task TaskID, id ArtifactID) (uint64, error) {
	if !validID(string(id)) {
		return 0, ErrInvalid
	}
	if _, err := a.local.GetTask(owner, task); err != nil {
		return 0, err
	}
	head, _, err := read(a.local.db, historyNamespace("artifacts", owner, task), string(id), decodeHead)
	return head, err
}

func (a *Artifacts) latestVersion(owner project.ID, task TaskID, id ArtifactID) (ArtifactVersion, error) {
	head, err := a.readHead(owner, task, id)
	if err != nil {
		return ArtifactVersion{}, err
	}
	record, err := a.readVersion(owner, task, id, head)
	return record.ArtifactVersion, err
}

func (a *Artifacts) readVersion(owner project.ID, task TaskID, id ArtifactID, revision uint64) (artifactRecord, error) {
	record, _, err := read(a.local.db, artifactVersionNamespace(owner, task, id), versionKey(revision), decodeVersion)
	if errors.Is(err, ErrNotFound) {
		return artifactRecord{}, store.ErrCorrupt
	}
	return record, err
}

func (a *Artifacts) commitVersion(record artifactRecord, previous uint64, kind string) (ArtifactVersion, error) {
	value, err := json.Marshal(record)
	if err != nil {
		return ArtifactVersion{}, ErrInvalid
	}
	head := historyNamespace("artifacts", record.ProjectID, record.TaskID)
	history := artifactVersionNamespace(record.ProjectID, record.TaskID, record.ID)
	id, key := string(record.ID), versionKey(record.Version)
	var expected []byte
	if previous != 0 {
		expected = []byte(versionKey(previous))
	}
	event := AuditEvent{
		Kind: kind, ProjectID: record.ProjectID, TaskID: record.TaskID, ArtifactID: record.ID,
		Revision: record.Version, At: record.RecordedAt,
	}
	err = commitTracking(a.local.db,
		[]store.Condition{{Namespace: head, Key: id, Expected: expected}, {Namespace: history, Key: key}},
		[]store.Change{{Namespace: head, Key: id, Value: []byte(key)}, {Namespace: history, Key: key, Value: value}},
		event,
	)
	if err != nil {
		return ArtifactVersion{}, err
	}
	return record.ArtifactVersion, nil
}

func artifactVersionNamespace(owner project.ID, task TaskID, id ArtifactID) string {
	return historyNamespace("artifact_versions", owner, task) + "." + string(id)
}

func versionKey(revision uint64) string {
	return fmt.Sprintf("%016x", revision)
}

func validVersionKey(key string) bool {
	n, err := strconv.ParseUint(key, 16, 64)
	return err == nil && n != 0 && versionKey(n) == key
}

func decodeHead(_ string, key string, value []byte) (uint64, error) {
	if !validID(key) || !validVersionKey(string(value)) {
		return 0, store.ErrCorrupt
	}
	head, _ := strconv.ParseUint(string(value), 16, 64)
	return head, nil
}

func decodeVersion(namespace, key string, value []byte) (artifactRecord, error) {
	var record struct {
		artifactRecord
		Size *int64 `json:"size"`
	}
	if jsonv2.Unmarshal(value, &record, jsonv2.RejectUnknownMembers(true)) != nil ||
		!validID(string(record.ID)) || !validID(record.BlobID) ||
		artifactVersionNamespace(record.ProjectID, record.TaskID, record.ID) != namespace ||
		record.Version == 0 || versionKey(record.Version) != key ||
		!validText(record.Title, "") || !record.Provenance.valid() || record.RecordedAt.IsZero() ||
		record.Size == nil || *record.Size < 0 || !project.ID(record.SHA256).Valid() {
		return artifactRecord{}, store.ErrCorrupt
	}
	record.artifactRecord.Size = *record.Size
	return record.artifactRecord, nil
}

func (r artifactRecord) blobName() string {
	return strings.Join([]string{string(r.ProjectID), string(r.TaskID), string(r.ID), r.BlobID}, ".")
}
