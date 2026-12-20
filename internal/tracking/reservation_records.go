package tracking

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	reservationAuditNamespace    = "execution.reservations"
	reservationHeadNamespace     = "execution.reservations.head"
	reservationActiveNamespace   = "execution.reservations.active"
	reservationIdentityNamespace = "execution.reservations.identities"
	reservationHeadKey           = "global"
	reservationFormatKey         = "format"
	reservationFormat            = "1"
)

type reservationHead struct {
	Generation uint64    `json:"generation"`
	Active     uint64    `json:"active"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func (head reservationHead) releasedCount() uint64 {
	// An active claim accounts for one mutation, and a released claim for two.
	return (head.Generation - head.Active) / 2
}

type reservationObservation struct {
	active, released uint64
	latest           time.Time
}

func (seen *reservationObservation) noteMutation(at time.Time) {
	if at.After(seen.latest) {
		seen.latest = at
	}
}

func (seen reservationObservation) validate(head reservationHead) error {
	released := head.releasedCount()
	if seen.active > head.Active || seen.released > released {
		return store.ErrCorrupt
	}
	// Once all lifecycles are accounted for, their latest mutation wrote the head.
	if seen.active == head.Active && seen.released == released && !seen.latest.Equal(head.UpdatedAt) {
		return store.ErrCorrupt
	}
	return nil
}

type reservationRecord struct {
	Kind string `json:"kind"`
	Reservation
}

func reservationNamespace(owner project.ID) string {
	return reservationAuditNamespace + "." + string(owner)
}

func reservationActiveKey(owner project.ID, task TaskID) string {
	return string(owner) + "/" + string(task)
}

// Cardless work has an independent index subject for each claim. The
// prefix is outside the valid task ID format, so a card cannot alias it.
func (claim Reservation) activeSubject() TaskID {
	if claim.TaskID == "" {
		return TaskID("script-" + string(claim.ID))
	}
	return claim.TaskID
}

func validActiveSubject(subject TaskID, id ClaimID) bool {
	return subject.Valid() || subject == (Reservation{ID: id}).activeSubject()
}

func validRunSubject(task TaskID, revision uint64, cardless bool) bool {
	return task.Valid() && revision > 0 || task == "" && revision == 0 && cardless
}

func parseReservationActiveKey(key string) (project.ID, TaskID) {
	owner, task, _ := strings.Cut(key, "/")
	return project.ID(owner), TaskID(task)
}

func readReservationHead(view recordGetter) (reservationHead, []byte, error) {
	head, raw, err := read(view, reservationHeadNamespace, reservationHeadKey, decodeReservationHead)
	format, formatErr := view.Get(reservationHeadNamespace, reservationFormatKey)
	switch {
	case errors.Is(err, ErrNotFound) && formatErr == nil && format == nil:
		return reservationHead{}, nil, nil
	case err != nil || formatErr != nil || string(format) != reservationFormat:
		return reservationHead{}, nil, store.ErrCorrupt
	default:
		return head, raw, nil
	}
}

func decodeReservationHead(_ string, _ string, data []byte) (reservationHead, error) {
	var raw struct {
		Generation uint64         `json:"generation"`
		Active     *uint64        `json:"active"`
		UpdatedAt  jsontext.Value `json:"updated_at"`
	}
	var at time.Time
	if json.Unmarshal(data, &raw, json.RejectUnknownMembers(true)) != nil ||
		raw.Generation == 0 || raw.Active == nil || *raw.Active > raw.Generation ||
		(raw.Generation-*raw.Active)%2 != 0 || !decodeExecutionTime(raw.UpdatedAt, &at) {
		return reservationHead{}, store.ErrCorrupt
	}
	return reservationHead{Generation: raw.Generation, Active: *raw.Active, UpdatedAt: at}, nil
}

func readClaim(view recordGetter, owner project.ID, id ClaimID) (Reservation, []byte, error) {
	return read(view, reservationNamespace(owner), string(id), decodeReservation)
}

func decodeReservation(namespace, key string, data []byte) (Reservation, error) {
	var raw struct {
		Reservation
		Kind       string         `json:"kind"`
		ReservedAt jsontext.Value `json:"reserved_at"`
		ReleasedAt jsontext.Value `json:"released_at"`
		ReleasedBy jsontext.Value `json:"released_by"`
	}
	if json.Unmarshal(data, &raw, json.RejectUnknownMembers(true)) != nil {
		return Reservation{}, store.ErrCorrupt
	}
	claim := raw.Reservation
	if !claim.ID.Valid() || string(claim.ID) != key || !claim.ProjectID.Valid() ||
		reservationNamespace(claim.ProjectID) != namespace || !validRunSubject(claim.TaskID, claim.TaskRevision, claim.Autopilot.Skill != "") ||
		claim.Autopilot != (autopilotClaim{}) && (!claim.Autopilot.valid() || claim.TAD || claim.qaRunningStage()) ||
		claim.TAD && claim.qaRunningStage() || claim.QASpecialized != "" && (!claim.QASpecialized.valid() || claim.QACorrectness) ||
		!decodeExecutionTime(raw.ReservedAt, &claim.ReservedAt) {
		return Reservation{}, store.ErrCorrupt
	}
	switch {
	case claim.Revision == 1 && raw.Kind == "reserved" && raw.ReleasedAt == nil && raw.ReleasedBy == nil:
		return claim, nil
	case claim.Revision == 2 && raw.Kind == "released" && decodeExecutionTime(raw.ReleasedAt, &claim.ReleasedAt) &&
		!claim.ReleasedAt.Before(claim.ReservedAt) && json.Unmarshal(raw.ReleasedBy, &claim.ReleasedBy) == nil && ValidInboxActor(claim.ReleasedBy):
		return claim, nil
	default:
		return Reservation{}, store.ErrCorrupt
	}
}

func decodeReservationTask(namespace, key string, data []byte) (Task, error) {
	var members map[string]jsontext.Value
	if json.Unmarshal(data, &members) != nil {
		return Task{}, store.ErrCorrupt
	}
	// Task decoding allows unknown fields and the original schema without
	// workflow fields. Reject aliases of admission fields even if a legacy
	// fallback would otherwise hide them.
	for name, value := range members {
		canonical := strings.ToLower(name)
		switch canonical {
		case "id", "project_id", "revision", "phase", "status", "stopped":
			if name != canonical || value.Kind() == 'n' {
				return Task{}, store.ErrCorrupt
			}
		}
	}
	// Admission and reference checks compare task timestamps. Apply the
	// ledger's lossless precision rule before the inherited task decoder.
	for _, name := range []string{"created_at", "updated_at"} {
		var exact time.Time
		value := members[name]
		if value.Kind() != '"' || unmarshalInboxTime(value, &exact) != nil {
			return Task{}, store.ErrCorrupt
		}
	}
	return decodeTask(namespace, key, data)
}

func validateClaimReferences(view recordGetter, head reservationHead, claim Reservation) error {
	_, err := readClaimTask(view, head, claim)
	return err
}

func readClaimTask(view recordGetter, head reservationHead, claim Reservation) (Task, error) {
	if claim.ReservedAt.After(head.UpdatedAt) || claim.ReleasedAt.After(head.UpdatedAt) {
		return Task{}, store.ErrCorrupt
	}
	identityOwner, err := view.Get(reservationIdentityNamespace, string(claim.ID))
	if err != nil || string(identityOwner) != string(claim.ProjectID) {
		return Task{}, store.ErrCorrupt
	}
	if _, _, err := readProject(view, claim.ProjectID); err != nil {
		return Task{}, store.ErrCorrupt
	}
	if claim.TaskID == "" {
		return Task{ProjectID: claim.ProjectID, Phase: claim.Autopilot.Phase, Status: StatusQueued}, nil
	}
	task, _, err := readStoredTask(view, claim.ProjectID, claim.TaskID, decodeReservationTask)
	if err != nil || task.Revision < claim.TaskRevision || claim.ReservedAt.Before(task.CreatedAt) {
		return Task{}, store.ErrCorrupt
	}
	// Later task revisions may change eligibility without invalidating the claim.
	if task.Revision == claim.TaskRevision &&
		(claim.ReservedAt.Before(task.UpdatedAt) || claim.Autopilot.Phase != "" && task.Phase != claim.Autopilot.Phase || (!claim.TAD && !eligibilityStatus(task, claim.qaRunningStage())) || task.Stopped) {
		return Task{}, store.ErrCorrupt
	}
	return task, nil
}

func reservationPrecedes(released, next Reservation) bool {
	return !released.ReleasedAt.After(next.ReservedAt) && released.TaskRevision <= next.TaskRevision
}

func validateClaimOwnership(view recordGetter, head reservationHead, claim Reservation) (Reservation, error) {
	active, err := lookupActiveClaim(view, head, claim.ProjectID, claim.activeSubject())
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Reservation{}, err
	}
	if (active.ID == claim.ID) != (claim.Revision == 1) {
		return Reservation{}, store.ErrCorrupt
	}
	if claim.Revision == 2 && err == nil && !reservationPrecedes(claim, active) {
		return Reservation{}, store.ErrCorrupt
	}
	return active, nil
}

type activeReservationObservation struct {
	claim Reservation
	head  reservationHead
}

// readActiveReservation validates the task-scoped evidence and retains the
// head so a caller can check it against other claims read in the same view.
func readActiveReservation(db recordGetter, owner project.ID, id TaskID) (activeReservationObservation, error) {
	head, _, err := readReservationHead(db)
	if err != nil {
		return activeReservationObservation{}, err
	}
	claim, err := lookupActiveClaim(db, head, owner, id)
	if err != nil {
		return activeReservationObservation{}, err
	}
	if err := (reservationObservation{active: 1, latest: claim.ReservedAt}).validate(head); err != nil {
		return activeReservationObservation{}, err
	}
	return activeReservationObservation{claim: claim, head: head}, nil
}

func lookupActiveClaim(view recordGetter, head reservationHead, owner project.ID, task TaskID) (Reservation, error) {
	value, err := view.Get(reservationActiveNamespace, reservationActiveKey(owner, task))
	if value == nil && err == nil {
		err = ErrNotFound
	}
	if err != nil {
		return Reservation{}, err
	}
	return resolveActiveClaim(view, head, owner, task, ClaimID(value))
}

func resolveActiveClaim(view recordGetter, head reservationHead, owner project.ID, task TaskID, id ClaimID) (Reservation, error) {
	if !id.Valid() || head.Active == 0 {
		return Reservation{}, store.ErrCorrupt
	}
	claim, _, err := readClaim(view, owner, id)
	if err != nil || claim.activeSubject() != task || claim.Revision != 1 {
		return Reservation{}, store.ErrCorrupt
	}
	if err := validateClaimReferences(view, head, claim); err != nil {
		return Reservation{}, err
	}
	return claim, nil
}

type reservationUsage struct {
	project uint64
	phases  map[Phase]phaseReservationUsage
	task    ClaimID
}

type phaseReservationUsage struct {
	count   int
	example ClaimID
}

func readReservationUsage(view store.RecordView, head reservationHead, owner project.ID, task TaskID, firstEnabledAt time.Time) (reservationUsage, error) {
	usage := reservationUsage{phases: make(map[Phase]phaseReservationUsage)}
	seen := reservationObservation{active: head.Active}
	after := ""
	remaining := head.Active
	for {
		rows, err := view.Scan(reservationActiveNamespace, after, MaxPageSize)
		if err != nil || uint64(len(rows)) > remaining {
			return reservationUsage{}, store.ErrCorrupt
		}
		for _, row := range rows {
			rowOwner, rowTask := parseReservationActiveKey(row.Key)
			id := ClaimID(row.Value)
			if !rowOwner.Valid() || !validActiveSubject(rowTask, id) {
				return reservationUsage{}, store.ErrCorrupt
			}
			claim, err := resolveActiveClaim(view, head, rowOwner, rowTask, id)
			if err != nil {
				return reservationUsage{}, err
			}
			seen.noteMutation(claim.ReservedAt)
			if rowOwner == owner {
				if claim.ReservedAt.Before(firstEnabledAt) {
					return reservationUsage{}, store.ErrCorrupt
				}
				usage.project++
				if claim.Autopilot.Phase != "" {
					phase := usage.phases[claim.Autopilot.Phase]
					phase.count++
					phase.example = claim.ID
					usage.phases[claim.Autopilot.Phase] = phase
				}
				if rowTask == task {
					usage.task = claim.ID
				}
			}
		}
		remaining -= uint64(len(rows))
		if len(rows) < MaxPageSize {
			break
		}
		after = rows[len(rows)-1].Key
	}
	if remaining != 0 {
		return reservationUsage{}, store.ErrCorrupt
	}
	if err := seen.validate(head); err != nil {
		return reservationUsage{}, err
	}
	return usage, nil
}
