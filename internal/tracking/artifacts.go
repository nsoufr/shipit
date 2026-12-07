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

const emptyArtifactSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

type ArtifactID string

// Valid reports whether id has the local artifact ID format.
func (id ArtifactID) Valid() bool { return validID(string(id)) }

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
	Title      string     `json:"title"`
	Provenance Provenance `json:"provenance"`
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
	return a.createArtifact(owner, task, ArtifactID(newID()), draft, body)
}

func (a *Artifacts) createArtifact(owner project.ID, task TaskID, id ArtifactID, draft ArtifactDraft, body io.Reader) (ArtifactVersion, error) {
	provenance := draft.Provenance.Normalized()
	if !validText(draft.Title, "") || !provenance.Valid() || body == nil {
		return ArtifactVersion{}, ErrInvalid
	}
	if _, err := a.local.GetTask(owner, task); err != nil {
		return ArtifactVersion{}, err
	}
	record := artifactRecord{
		ArtifactVersion: ArtifactVersion{
			ID: id, ProjectID: owner, TaskID: task, Version: 1,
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
	provenance := draft.Provenance.Normalized()
	if !validText(draft.Title, "") || !provenance.Valid() || body == nil {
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
	record, _, err := readArtifactVersion(a.local.db, owner, task, id, revision)
	return record, err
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
			record, _, err := readArtifactVersion(a.local.db, owner, task, id, head)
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
	return listCommittedVersions(a.local.db, namespace, head, request, func(namespace, key string, value []byte) (ArtifactVersion, error) {
		record, err := decodeVersion(namespace, key, value)
		return record.ArtifactVersion, err
	})
}

func (a *Artifacts) readHead(owner project.ID, task TaskID, id ArtifactID) (uint64, error) {
	if !id.Valid() {
		return 0, ErrInvalid
	}
	if _, err := a.local.GetTask(owner, task); err != nil {
		return 0, err
	}
	head, _, err := readArtifactHead(a.local.db, owner, task, id)
	return head, err
}

func (a *Artifacts) latestVersion(owner project.ID, task TaskID, id ArtifactID) (ArtifactVersion, error) {
	head, err := a.readHead(owner, task, id)
	if err != nil {
		return ArtifactVersion{}, err
	}
	record, _, err := readArtifactVersion(a.local.db, owner, task, id, head)
	return record.ArtifactVersion, err
}

func readArtifactHead(db recordGetter, owner project.ID, task TaskID, id ArtifactID) (uint64, []byte, error) {
	return read(db, historyNamespace("artifacts", owner, task), string(id), decodeHead)
}

func readArtifactVersion(db recordGetter, owner project.ID, task TaskID, id ArtifactID, revision uint64) (artifactRecord, []byte, error) {
	record, raw, err := read(db, artifactVersionNamespace(owner, task, id), versionKey(revision), decodeVersion)
	if errors.Is(err, ErrNotFound) {
		return artifactRecord{}, nil, store.ErrCorrupt
	}
	return record, raw, err
}

func (l *Local) artifactVersionConditions(owner project.ID, task TaskID, id ArtifactID, version uint64, rawHead []byte) ([]store.Condition, error) {
	namespace := historyNamespace("artifacts", owner, task)
	versionNamespace := artifactVersionNamespace(owner, task, id)
	key := versionKey(version)
	_, rawVersion, err := readArtifactVersion(l.db, owner, task, id, version)
	if err != nil {
		return nil, err
	}
	return []store.Condition{
		{Namespace: namespace, Key: string(id), Expected: rawHead},
		{Namespace: versionNamespace, Key: key, Expected: rawVersion},
	}, nil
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

// Valid reports whether materialized version metadata satisfies the tracking schema.
func (v ArtifactVersion) Valid() bool {
	return v.ProjectID.Valid() && v.TaskID.Valid() && v.ID.Valid() &&
		v.Version != 0 && validText(v.Title, "") && v.Provenance.Valid() && !v.RecordedAt.IsZero() &&
		v.Size >= 0 && project.ID(v.SHA256).Valid() && (v.Size != 0 || v.SHA256 == emptyArtifactSHA256)
}

func decodeVersion(namespace, key string, value []byte) (artifactRecord, error) {
	var record struct {
		artifactRecord
		Size *int64 `json:"size"`
	}
	if jsonv2.Unmarshal(value, &record, jsonv2.RejectUnknownMembers(true)) != nil || record.Size == nil {
		return artifactRecord{}, store.ErrCorrupt
	}
	record.artifactRecord.Size = *record.Size
	if !record.ArtifactVersion.Valid() || !validID(record.BlobID) ||
		artifactVersionNamespace(record.ProjectID, record.TaskID, record.ID) != namespace ||
		versionKey(record.Version) != key {
		return artifactRecord{}, store.ErrCorrupt
	}
	return record.artifactRecord, nil
}

func (r artifactRecord) blobName() string {
	return strings.Join([]string{string(r.ProjectID), string(r.TaskID), string(r.ID), r.BlobID}, ".")
}
