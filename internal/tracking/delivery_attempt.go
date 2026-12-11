package tracking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

const (
	deliveryRuns            = "deployment.attempts"
	deliveryActive          = "deployment.active"
	deliveryLatest          = "deployment.latest"
	deliveryRetry           = 30 * time.Second
	deliveryEnrichmentRetry = 5 * time.Minute
)

type DeliveryAttempt struct {
	ID         RunID           `json:"id"`
	Subject    DeliverySubject `json:"subject"`
	Version    ProbeVersion    `json:"accepted_probe"`
	ScriptSHA  string          `json:"script_sha256"`
	Control    uint64          `json:"execution_revision"`
	StartedAt  time.Time       `json:"started_at"`
	FinishedAt time.Time       `json:"finished_at,omitzero"`
	Lifecycle  string          `json:"lifecycle"`
	StopProof  string          `json:"stop_proof,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Result     *DeliveryResult `json:"result,omitempty"`
}

type DeliveryLaunch struct {
	Attempt                DeliveryAttempt
	Script                 string
	Services, Environments []string
	GapRequirements        []ProbeGapRequirement
}

func deliveryScriptSHA(script string) string {
	digest := sha256.Sum256([]byte(script))
	return hex.EncodeToString(digest[:])
}

func readDeliveryAttempt(view recordGetter, id RunID) (DeliveryAttempt, error) {
	run, _, err := read(view, deliveryRuns, string(id), func(_, key string, raw []byte) (DeliveryAttempt, error) {
		var run DeliveryAttempt
		if json.Unmarshal(raw, &run, json.RejectUnknownMembers(true)) != nil || string(run.ID) != key || !run.ID.Valid() ||
			!run.Subject.valid() || run.Version.Version == 0 || !run.Version.RunID.Valid() || run.Control == 0 ||
			len(run.ScriptSHA) != 64 || !validInboxTime(run.StartedAt) ||
			run.Result != nil && !run.Result.valid() {
			return DeliveryAttempt{}, store.ErrCorrupt
		}
		return run, nil
	})
	return run, err
}

func readDeliveryIndex(view recordGetter, namespace, key string) (DeliveryAttempt, error) {
	raw, err := view.Get(namespace, key)
	if err != nil || raw == nil {
		return DeliveryAttempt{}, err
	}
	run, err := readDeliveryAttempt(view, RunID(raw))
	if errors.Is(err, ErrNotFound) {
		return DeliveryAttempt{}, store.ErrCorrupt
	}
	if err == nil && (namespace == deliveryActive && (string(run.Subject.Owner) != key ||
		run.Lifecycle != "prepared" && run.Lifecycle != "launching" && run.Lifecycle != "uncertain") ||
		namespace == deliveryLatest && buildIndexKey(run.Subject.Owner, run.Subject.Task) != key) {
		return DeliveryAttempt{}, store.ErrCorrupt
	}
	return run, err
}

func probeCapacity(view recordGetter, owner project.ID) (uint64, uint64, TaskID, error) {
	global, err := readProbeCount(view)
	if err != nil {
		return 0, 0, "", err
	}
	setup, err := readProbeHead(view, owner)
	if err != nil {
		return 0, 0, "", err
	}
	delivery, err := readDeliveryIndex(view, deliveryActive, string(owner))
	var slots uint64
	if setup.Active {
		slots++
	}
	if delivery.ID != "" {
		slots++
	}
	if slots > global {
		return 0, 0, "", store.ErrCorrupt
	}
	return global, slots, delivery.Subject.Task, err
}

func (r *Reservations) BeginDelivery(owner project.ID, taskID TaskID, pull scm.PullRequest) (DeliveryLaunch, error) {
	limits, err := r.limits(owner)
	if err != nil {
		return DeliveryLaunch{}, err
	}
	id := RunID("run_" + newID())
	var launch DeliveryLaunch
	err = r.local.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		task, _, err := readTask(view, owner, taskID)
		if err != nil {
			return nil, nil, err
		}
		_, definition := r.settings.Flow(owner)
		replaced, err := legacyPhaseReplaced(view, definition, owner, task.Phase)
		if err != nil || replaced || task.FlowCard {
			return nil, nil, err
		}
		subject, err := readDeliverySubject(view, task, pull)
		if err != nil || subject == (DeliverySubject{}) {
			return nil, nil, err
		}
		graph, _, err := readTaskGraph(view, owner)
		if err != nil || len(deliveryChildren(graph, taskID)) != 0 {
			return nil, nil, err
		}
		current, err := readLeafDelivery(view, subject)
		if err != nil {
			return nil, nil, err
		}
		if current.State == DeliveryDeployed && graph.Parents[taskID] != "" {
			changes, events, err := aggregateAncestors(view, subject, r.local.updatedAt(current.ObservedAt), nil, nil)
			if err != nil || len(changes) != 0 {
				return changes, events, err
			}
		}
		control, _, err := readProjectExecution(view, owner)
		if err != nil || control.State != ExecutionEnabled {
			return nil, nil, err
		}
		accepted, candidate, err := currentDeliveryProbe(view, owner)
		if err != nil || accepted.Version == 0 {
			return nil, nil, err
		}
		count, slots, _, err := probeCapacity(view, owner)
		if err != nil || slots != 0 {
			return nil, nil, err
		}
		tasks, _, err := readReservationHead(view)
		if err != nil {
			return nil, nil, err
		}
		usage, err := readReservationUsage(view, tasks, owner, taskID, time.Time{})
		if err != nil {
			return nil, nil, err
		}
		if usage.task != "" || usage.project >= limits.project || count == ^uint64(0) ||
			limits.global > 0 && (count >= limits.global || tasks.Active >= limits.global-count) {
			return nil, nil, ErrReservationCapacity
		}
		prior, err := readDeliveryIndex(view, deliveryLatest, buildIndexKey(owner, taskID))
		if err != nil {
			return nil, nil, err
		}
		at, err := r.local.executionMutationTime()
		if err != nil {
			return nil, nil, err
		}
		if current.State == DeliveryDeployed && (!current.ActualAt.IsZero() ||
			prior.Subject == subject && prior.Version == accepted && at.Before(prior.FinishedAt.Add(deliveryEnrichmentRetry))) {
			return nil, nil, nil
		}
		if prior.Subject == subject && prior.Version == accepted && prior.Control == control.Revision && at.Before(prior.FinishedAt.Add(deliveryRetry)) {
			return nil, nil, nil
		}
		run := DeliveryAttempt{ID: id, Subject: subject, Version: accepted,
			ScriptSHA: deliveryScriptSHA(candidate.Script), Control: control.Revision, StartedAt: at, Lifecycle: "prepared"}
		launch = DeliveryLaunch{Attempt: run, Script: candidate.Script, Services: candidate.Services, Environments: candidate.Environments,
			GapRequirements: candidate.GapRequirements}
		return deliveryAttemptBatch(run,
			probeCountChange(count+1),
			store.Change{Namespace: deliveryActive, Key: string(owner), Value: []byte(run.ID)},
			store.Change{Namespace: deliveryLatest, Key: buildIndexKey(owner, taskID), Value: []byte(run.ID)})
	})
	return launch, err
}

func deliveryAttemptBatch(run DeliveryAttempt, extra ...store.Change) ([]store.Change, []store.NewEvent, error) {
	raw, err := json.Marshal(run)
	if err != nil {
		return nil, nil, err
	}
	return append(extra, store.Change{Namespace: deliveryRuns, Key: string(run.ID), Value: raw}),
		[]store.NewEvent{{Namespace: deliveryRuns, Data: raw}}, nil
}

func deliveryAuthority(view recordGetter, run DeliveryAttempt) (bool, error) {
	owner := run.Subject.Owner
	control, _, err := readProjectExecution(view, owner)
	if err != nil || control.State != ExecutionEnabled || control.Revision != run.Control {
		return false, err
	}
	task, _, err := readTask(view, owner, run.Subject.Task)
	if err != nil {
		return false, err
	}
	replaced, err := legacyPhaseReplaced(view, flow.Definition{}, owner, task.Phase)
	if err != nil || replaced {
		return false, err
	}
	subject, err := readDeliverySubject(view, task, run.Subject.Pull)
	if err != nil || subject != run.Subject {
		return false, err
	}
	graph, _, err := readTaskGraph(view, owner)
	if err != nil || len(deliveryChildren(graph, task.ID)) != 0 {
		return false, err
	}
	accepted, candidate, err := currentDeliveryProbe(view, owner)
	return accepted == run.Version && deliveryScriptSHA(candidate.Script) == run.ScriptSHA, err
}

func (l *Local) DeliveryAuthorized(run DeliveryAttempt) (bool, error) {
	var authorized bool
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		authorized, err = deliveryAuthority(view, run)
		return err
	})
	return authorized, err
}

func (l *Local) StartDelivery(run DeliveryAttempt) error {
	return l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		stored, err := readDeliveryIndex(view, deliveryActive, string(run.Subject.Owner))
		if err != nil {
			return nil, nil, err
		}
		if stored != run || stored.Lifecycle != "prepared" {
			return nil, nil, ErrConflict
		}
		ok, err := deliveryAuthority(view, run)
		if err != nil {
			return nil, nil, err
		}
		if !ok {
			return nil, nil, ErrConflict
		}
		run.Lifecycle = "launching"
		return deliveryAttemptBatch(run)
	})
}

func (l *Local) RecoverDelivery(ctx context.Context) error {
	for cursor := ""; ctx.Err() == nil; {
		rows, err := l.db.Scan(deliveryActive, cursor, MaxPageSize)
		if err != nil {
			return err
		}
		for _, row := range rows {
			run, err := readDeliveryIndex(l.db, deliveryActive, row.Key)
			if err != nil {
				return err
			}
			switch run.Lifecycle {
			case "prepared":
				err = l.FinishDelivery(run, true, "interrupted-before-launch", nil)
			case "launching":
				err = l.FinishDelivery(run, false, "interrupted-launch-ownership-unknown", nil)
			}
			if err != nil {
				return err
			}
			cursor = row.Key
		}
		if len(rows) < MaxPageSize {
			return nil
		}
	}
	return ctx.Err()
}
