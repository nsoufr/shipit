package tracking

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const recoveryNamespace = "execution.recovery"
const recoveryActor = "daemon startup recovery"

type RecoveryDisposition string

const (
	RecoveryNoLaunch  RecoveryDisposition = "no_launch_authorized"
	RecoveryUncertain RecoveryDisposition = "process_uncertain"
)

// RecoveryReceipt describes the daemon's observation of one exact attempt.
// ObservedAt records the recovery clock independently of reservation ordering.
type RecoveryReceipt struct {
	ProjectID    project.ID          `json:"project_id"`
	TaskID       TaskID              `json:"task_id"`
	TaskRevision uint64              `json:"task_revision"`
	ClaimID      ClaimID             `json:"claim_id"`
	RunID        RunID               `json:"run_id"`
	InboxID      InboxID             `json:"inbox_id"`
	Disposition  RecoveryDisposition `json:"disposition"`
	ObservedAt   time.Time           `json:"observed_at"`
}

// RecoverInterruptedExecutions reconciles outstanding claims before the daemon
// begins serving. Each disposition commits independently. An error stops the
// pass and leaves previous commits available to the next startup.
func (l *Local) RecoverInterruptedExecutions(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var head reservationHead
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		head, _, err = readReservationHead(view)
		if err != nil {
			return err
		}
		// Check aggregate ledger consistency before releasing any capacity.
		_, err = readReservationUsage(view, head, "", "", time.Time{})
		return err
	})
	if err != nil {
		return err
	}

	after := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var rows []store.Record
		err := l.db.ReadRecords(func(view store.RecordView) error {
			if err := expectRecoveryHead(view, head); err != nil {
				return err
			}
			var err error
			rows, err = view.Scan(reservationActiveNamespace, after, MaxPageSize)
			return err
		})
		if err != nil || len(rows) == 0 {
			return err
		}
		for _, row := range rows {
			head, err = l.recoverExecution(ctx, head, row)
			if err != nil {
				return err
			}
			after = row.Key
		}
	}
}

func expectRecoveryHead(db recordGetter, expected reservationHead) error {
	head, _, err := readReservationHead(db)
	if err != nil {
		return err
	}
	if head != expected {
		return ErrConflict
	}
	return nil
}

func (l *Local) recoverExecution(ctx context.Context, head reservationHead, row store.Record) (reservationHead, error) {
	if err := ctx.Err(); err != nil {
		return reservationHead{}, err
	}
	owner, task := parseReservationActiveKey(row.Key)
	id := ClaimID(row.Value)
	if !owner.Valid() || !validActiveSubject(task, id) || !id.Valid() {
		return reservationHead{}, store.ErrCorrupt
	}
	var observed eligibilityRecords
	var run Run
	var claim Reservation
	var stored RecoveryReceipt
	var existingInterruption bool
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		if err := expectRecoveryHead(&observed, head); err != nil {
			return err
		}
		var err error
		var binding runClaimObservation
		run, binding, err = readRunForBinding(&observed, owner, id)
		if err != nil {
			return inboxReferenceError(err)
		}
		claim = binding.claim
		if binding.active.ID != id || claim.activeSubject() != task {
			return store.ErrCorrupt
		}
		if run.TaskID != "" && run.Skill != "" && run.State == RunLaunchIntended {
			return nil
		}
		if task := binding.task; task.DecisionVersion != 0 {
			// Check the archived decision reference without using its action
			// or subjects to choose the recovery disposition.
			decision, err := readDecision(&observed, task, task.DecisionVersion)
			if err != nil || !decision.matchesRecordedTime(task, claim) {
				return errors.Join(store.ErrCorrupt, err)
			}
		}
		stored, _, err = read(&observed, recoveryNamespace, string(id), decodeRecoveryReceipt)
		if !errors.Is(err, ErrNotFound) {
			if err != nil {
				return err
			}
			return validateRecoveryReceipt(&observed, stored, claim, run)
		}
		entry, _, err := read(&observed, inboxNamespace(owner), string(id), decodeInboxEntry)
		if !errors.Is(err, ErrNotFound) {
			if err != nil || run.State != RunLaunchIntended || entry.Provenance.Author == recoveryActor || !isRunInterruption(entry, run) {
				return errors.Join(store.ErrCorrupt, err)
			}
			existingInterruption = true
		}
		return nil
	})
	if err == nil && run.TaskID != "" && run.Skill != "" && run.State == RunLaunchIntended {
		return head, l.FinishAutopilotCard(run, true)
	}
	if err != nil || stored.ClaimID != "" || existingInterruption {
		return head, err
	}

	at, err := l.executionMutationTime()
	if err != nil {
		return reservationHead{}, err
	}
	receipt := RecoveryReceipt{
		ProjectID: owner, TaskID: claim.TaskID, TaskRevision: claim.TaskRevision, ClaimID: id, RunID: run.ID,
		Disposition: RecoveryNoLaunch, ObservedAt: at,
	}
	var changes []store.Change
	var event store.NewEvent
	var writeErr error
	if run.State == RunLaunchIntended {
		receipt.Disposition, receipt.InboxID = RecoveryUncertain, InboxID(id)
		entry := InboxEntry{
			ID: receipt.InboxID, ProjectID: owner,
			InboxDraft: InboxDraft{
				Kind: InboxInterruptedRun, TaskID: claim.TaskID,
				Message:    fmt.Sprintf("Run %s for claim %s crossed launch intent before startup. Process status is unknown.", run.ID, id),
				ActionHint: "Inspect the harness session or process for this attempt before deciding how to proceed.",
				Provenance: Provenance{Source: SourceUnknown, Author: recoveryActor, Reference: string(run.ID)},
			},
			Revision: 1, CreatedAt: at, UpdatedAt: at,
		}
		if claim.TaskID == "" {
			entry.ActionHint = fmt.Sprintf("Verify the process has stopped, then run shipit flow release-claim --project-id %s --run-id %s --actor OPERATOR --note NOTE --resolve-inbox.", owner, run.ID)
		}
		var change store.Change
		change, event, writeErr = inboxWrite(entry, "inbox.created")
		changes = []store.Change{change}
	} else {
		if head.Generation == math.MaxUint64 {
			return reservationHead{}, ErrConflict
		}
		releasedAt := at
		if head.UpdatedAt.After(releasedAt) {
			releasedAt = head.UpdatedAt
		}
		head, claim = releaseReservation(head, claim, releasedAt, recoveryActor)
		changes, event, writeErr = reservationWrite(head, claim, false)
	}
	value, err := json.Marshal(receipt)
	if err != nil || writeErr != nil {
		return reservationHead{}, ErrInvalid
	}
	changes = append(changes, store.Change{Namespace: recoveryNamespace, Key: string(id), Value: value})
	events := []store.NewEvent{event, {Namespace: recoveryNamespace, Data: value}}
	if err := ctx.Err(); err != nil {
		return reservationHead{}, err
	}
	err = l.db.WriteIf(observed.conditions, changes, events)
	if errors.Is(err, store.ErrConflict) {
		err = ErrConflict
	}
	return head, err
}

// GetRecoveryReceipt reads the immutable disposition for a claim in its
// project. Current inbox read or resolution state does not alter the receipt.
func (l *Local) GetRecoveryReceipt(owner project.ID, claim ClaimID) (RecoveryReceipt, error) {
	if !owner.Valid() || !claim.Valid() {
		return RecoveryReceipt{}, ErrInvalid
	}
	var receipt RecoveryReceipt
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		receipt, _, err = read(view, recoveryNamespace, string(claim), decodeRecoveryReceipt)
		if err != nil {
			return err
		}
		if receipt.ProjectID != owner {
			return ErrNotFound
		}
		run, binding, err := readRunForBinding(view, owner, claim)
		if err != nil {
			return inboxReferenceError(err)
		}
		return validateRecoveryReceipt(view, receipt, binding.claim, run)
	})
	if err != nil {
		return RecoveryReceipt{}, err
	}
	return receipt, nil
}

func decodeRecoveryReceipt(_ string, key string, data []byte) (RecoveryReceipt, error) {
	var row struct {
		RecoveryReceipt
		RunID      *RunID         `json:"run_id"`
		InboxID    *InboxID       `json:"inbox_id"`
		ObservedAt jsontext.Value `json:"observed_at"`
	}
	if json.Unmarshal(data, &row, json.RejectUnknownMembers(true)) != nil ||
		row.RunID == nil || row.InboxID == nil || !decodeExecutionTime(row.ObservedAt, &row.RecoveryReceipt.ObservedAt) {
		return RecoveryReceipt{}, store.ErrCorrupt
	}
	receipt := row.RecoveryReceipt
	receipt.RunID, receipt.InboxID = *row.RunID, *row.InboxID
	if !receipt.ProjectID.Valid() || !validRunSubject(receipt.TaskID, receipt.TaskRevision, true) ||
		!receipt.ClaimID.Valid() || string(receipt.ClaimID) != key ||
		receipt.RunID != "" && receipt.RunID != runIDForClaim(receipt.ClaimID) {
		return RecoveryReceipt{}, store.ErrCorrupt
	}
	switch {
	case receipt.Disposition == RecoveryNoLaunch && receipt.InboxID == "":
		return receipt, nil
	case receipt.Disposition == RecoveryUncertain && receipt.RunID != "" && receipt.InboxID == InboxID(receipt.ClaimID):
		return receipt, nil
	default:
		return RecoveryReceipt{}, store.ErrCorrupt
	}
}

func validateRecoveryReceipt(db recordGetter, receipt RecoveryReceipt, claim Reservation, run Run) error {
	if receipt.ProjectID != claim.ProjectID || receipt.TaskID != claim.TaskID ||
		receipt.TaskRevision != claim.TaskRevision || receipt.RunID != run.ID {
		return store.ErrCorrupt
	}
	if receipt.Disposition == RecoveryNoLaunch {
		if run.State == RunLaunchIntended || claim.Revision != 2 || claim.ReleasedBy != recoveryActor ||
			claim.ReleasedAt.Before(receipt.ObservedAt) {
			return store.ErrCorrupt
		}
		return nil
	}
	if run.State != RunLaunchIntended {
		return store.ErrCorrupt
	}
	entry, _, err := read(db, inboxNamespace(receipt.ProjectID), string(receipt.InboxID), decodeInboxEntry)
	if err != nil || !isRunInterruption(entry, run) ||
		!entry.CreatedAt.Equal(receipt.ObservedAt) || len(entry.Artifacts) != 0 {
		return store.ErrCorrupt
	}
	return nil
}

// isRunInterruption recognizes an existing exact notice, including notices
// created by a retired worker before startup recovery handled its claim.
func isRunInterruption(entry InboxEntry, run Run) bool {
	return entry.Kind == InboxInterruptedRun && entry.ProjectID == run.ProjectID &&
		entry.TaskID == run.TaskID && entry.ID == InboxID(run.ClaimID) &&
		entry.Provenance.Reference == string(run.ID) && entry.ActionHint != ""
}
