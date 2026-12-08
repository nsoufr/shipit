package tracking

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const tadActive = "tad.active"
const tadPlanHeads = "tad.plan_heads"

func tadSchedules(owner project.ID, task TaskID) string {
	return historyNamespace("tad_schedules", owner, task)
}
func tadPlans(owner project.ID, task TaskID) string {
	return historyNamespace("tad_plans", owner, task)
}

func tadScheduleID(attempt RunID, version uint64) string {
	sum := sha256.Sum256([]byte(string(attempt) + "/" + versionKey(version)))
	return hex.EncodeToString(sum[:16])
}

func readTADSchedule(db recordGetter, owner project.ID, task TaskID, id string) (TADSchedule, TADPlan, error) {
	s, _, err := read(db, tadSchedules(owner, task), id, func(_ string, key string, raw []byte) (TADSchedule, error) {
		var schedule TADSchedule
		if json.Unmarshal(raw, &schedule, inboxDecodeOptions) != nil ||
			!schedule.Valid() || schedule.Subject.Owner != owner || schedule.Subject.Task != task || schedule.ID != key {
			return TADSchedule{}, store.ErrCorrupt
		}
		return schedule, nil
	})
	if err != nil {
		return s, TADPlan{}, err
	}
	receipt := deliveryReceipt{Subject: s.Subject, Attempt: s.Attempt, DeploymentID: s.DeploymentID, ObservedAt: s.ConfirmedAt}
	delivery, err := readDeliveryReceipt(db, receipt)
	if err != nil {
		return s, TADPlan{}, err
	}
	anchor := delivery.ObservedAt
	if s.AnchorSource == "actual_deployment" {
		anchor = delivery.ActualAt
	}
	if delivery.State != DeliveryDeployed || !s.Anchor.Equal(anchor) {
		return s, TADPlan{}, store.ErrCorrupt
	}
	var plan TADPlan
	if s.PlanVersion != 0 {
		plan, err = readTADPlan(db, owner, task, s.PlanVersion)
		if err != nil {
			return s, TADPlan{}, err
		}
		pr := (BuildPull{Number: s.Subject.Pull.Number, Head: s.Subject.Head}).Revision(s.Subject.Pull.Repository)
		if plan.Source != s.Source || !plan.matchesSubject(s.Subject.Decision, s.Subject.HeadGeneration, pr) ||
			plan.At.After(s.CreatedAt) || len(plan.Offsets) != 0 && !slices.Equal(plan.Offsets, s.Offsets) ||
			!slices.Equal(tadGaps(plan.Source.ReleaseDecision == 0, s.Source, plan, delivery.environments), s.Gaps) {
			return s, TADPlan{}, store.ErrCorrupt
		}
	}
	return s, plan, nil
}

func readTADActive(db recordGetter, owner project.ID, task TaskID) (TADSchedule, error) {
	id, err := db.Get(tadActive, buildIndexKey(owner, task))
	if err != nil || id == nil {
		return TADSchedule{}, err
	}
	if !validID(string(id)) {
		return TADSchedule{}, store.ErrCorrupt
	}
	schedule, _, err := readTADSchedule(db, owner, task, string(id))
	return schedule, inboxReferenceError(err)
}

func readTADPlan(db recordGetter, owner project.ID, task TaskID, version uint64) (TADPlan, error) {
	p, _, err := read(db, tadPlans(owner, task), versionKey(version), func(_ string, key string, raw []byte) (TADPlan, error) {
		var plan TADPlan
		if json.Unmarshal(raw, &plan, inboxDecodeOptions) != nil ||
			!plan.Valid() || plan.ProjectID != owner || plan.TaskID != task || versionKey(plan.Version) != key {
			return TADPlan{}, store.ErrCorrupt
		}
		return plan, nil
	})
	return p, inboxReferenceError(err)
}

func readTADPlanHead(db recordGetter, owner project.ID, task TaskID) (TADPlan, error) {
	raw, err := db.Get(tadPlanHeads, buildIndexKey(owner, task))
	if err != nil || raw == nil {
		return TADPlan{}, err
	}
	var version uint64
	if json.Unmarshal(raw, &version) != nil || version == 0 {
		return TADPlan{}, store.ErrCorrupt
	}
	return readTADPlan(db, owner, task, version)
}

type tadBatch struct {
	changes []store.Change
	events  []store.NewEvent
}

func (b *tadBatch) add(namespace, key string, value any) {
	change, event := deliveryWrite(namespace, key, value)
	b.changes, b.events = append(b.changes, change), append(b.events, event)
}

func (b *tadBatch) inbox(entry InboxEntry, kind string) error {
	change, event, err := inboxWrite(entry, kind)
	if err == nil {
		b.changes, b.events = append(b.changes, change), append(b.events, event)
	}
	return err
}

func tadMissedNotice(s TADSchedule, window int, at time.Time) InboxEntry {
	job := s.Jobs[window-1]
	return InboxEntry{ID: InboxID(newID()), ProjectID: s.Subject.Owner, Revision: 1, CreatedAt: at, UpdatedAt: at,
		InboxDraft: InboxDraft{Kind: InboxMissedTAD, TaskID: s.Subject.Task,
			Message: fmt.Sprintf("Monitoring window %d was missed. Intended due time %s. Unsent intent time %s.",
				window, job.Due.Format(time.RFC3339Nano), job.Intent.Format(time.RFC3339Nano)),
			ActionHint: fmt.Sprintf("Use shipit tad run, skip or reschedule for task %s, schedule %s, window %d, revision %d.",
				s.Subject.Task, s.ID, window, job.Revision),
			Provenance: Provenance{Source: SourceUnknown, Author: "Shipit TAD scheduler", Reference: s.ID}}}
}

func (b *tadBatch) resolveNotice(view store.RecordView, s TADSchedule, job TADJob, at time.Time, actor, note string) error {
	if job.Notice == "" {
		return nil
	}
	ns := inboxNamespace(s.Subject.Owner)
	entry, _, err := read(view, ns, string(job.Notice), decodeInboxEntry)
	if errors.Is(err, ErrNotFound) || err == nil && (entry.Kind != InboxMissedTAD || entry.TaskID != s.Subject.Task ||
		entry.Provenance.Reference != s.ID) {
		return store.ErrCorrupt
	}
	if err != nil || entry.Resolution != nil {
		return err
	}
	if at.Before(entry.UpdatedAt) {
		at = entry.UpdatedAt
	}
	entry.Revision++
	entry.UpdatedAt = at
	entry.Resolution = &InboxResolution{InboxResolutionInput: InboxResolutionInput{Actor: actor,
		Disposition: InboxAcknowledged, Note: note}, At: at, Revision: entry.Revision}
	return b.inbox(entry, "inbox.resolved")
}

func (b *tadBatch) supersede(view store.RecordView, schedule TADSchedule, now time.Time) error {
	changed := false
	for i, job := range schedule.Jobs {
		if job.State == TADSkipped || job.State == TADSuperseded || job.State == TADAttempted {
			continue
		}
		if job.Revision == math.MaxUint64 {
			return store.ErrCorrupt
		}
		if err := b.resolveNotice(view, schedule, job, now, "Shipit TAD scheduler", "Superseded monitoring schedule."); err != nil {
			return err
		}
		job.State, job.Notice, job.Revision = TADSuperseded, "", job.Revision+1
		if validTADTime(now) && !now.Before(schedule.CreatedAt) {
			job.SupersededAt = now
		}
		schedule.Jobs[i], changed = job, true
	}
	if changed {
		b.add(tadSchedules(schedule.Subject.Owner, schedule.Subject.Task), schedule.ID, schedule)
	}
	return nil
}

func newTADSchedule(task Task, receipt deliveryReceipt, delivery DeliveryOutcome, plan TADPlan, source TADSource,
	offsets []int64, environments []string, now time.Time) TADSchedule {
	if len(plan.Offsets) != 0 {
		offsets = plan.Offsets
	}
	anchor := delivery.ActualAt
	if anchor.IsZero() {
		anchor = delivery.ObservedAt
	}
	s := TADSchedule{ID: tadScheduleID(receipt.Attempt, plan.Version), Subject: receipt.Subject, Attempt: receipt.Attempt,
		DeploymentID: receipt.DeploymentID, PlanVersion: plan.Version, Source: source,
		Anchor: anchor, AnchorSource: delivery.TimeSource, ConfirmedAt: receipt.ObservedAt,
		CreatedAt: now, Offsets: offsets, Gaps: tadGaps(task.ExternalReview, source, plan, environments)}
	state := TADScheduled
	if len(s.Gaps) != 0 {
		state = TADSetupGap
	}
	for _, offset := range offsets {
		due := anchor.Add(time.Duration(offset) * time.Second)
		s.Jobs = append(s.Jobs, TADJob{Due: due, Intent: due, State: state, Revision: 1})
	}
	return s
}

func (b *tadBatch) reconcile(view store.RecordView, task Task, plan TADPlan, source TADSource, control ExecutionControl,
	offsets []int64, now, startup time.Time) error {
	receipt, delivery, err := readTADDelivery(view, task)
	if err != nil {
		return err
	}
	active, err := readTADActive(view, task.ProjectID, task.ID)
	if err != nil {
		return err
	}
	key, ns := buildIndexKey(task.ProjectID, task.ID), tadSchedules(task.ProjectID, task.ID)
	if delivery.State != DeliveryDeployed {
		return b.supersede(view, active, now)
	}
	if !plan.matches(task, source) {
		plan = TADPlan{}
	}
	id := tadScheduleID(receipt.Attempt, plan.Version)
	created := active.ID != id
	cutoff := startup
	if control.State == ExecutionEnabled && control.Revision > 1 && control.UpdatedAt.After(cutoff) {
		cutoff = control.UpdatedAt
	}
	schedule := active
	if created {
		if err := b.supersede(view, active, now); err != nil {
			return err
		}
		prior, err := view.Get(ns, id)
		if err != nil || prior != nil {
			// An obsolete version-zero setup row must never become current again.
			return err
		}
		if active.Attempt == receipt.Attempt {
			delivery.TimeSource = active.AnchorSource
			if active.AnchorSource == "first_confirmed_observation" {
				delivery.ActualAt, delivery.ObservedAt = time.Time{}, active.Anchor
			}
		}
		schedule = newTADSchedule(task, receipt, delivery.DeliveryOutcome, plan, source, offsets, delivery.environments, now)
		if plan.At.After(now) || !schedule.Valid() {
			return ErrInvalid
		}
		if schedule.ConfirmedAt.After(cutoff) {
			cutoff = schedule.ConfirmedAt
		}
		if plan.At.After(cutoff) {
			cutoff = plan.At
		}
		b.changes = append(b.changes, store.Change{Namespace: tadActive, Key: key, Value: []byte(id)})
	}
	changed := created
	for i, job := range schedule.Jobs {
		if (job.State != TADScheduled && job.State != TADRequested) || !job.Intent.Before(cutoff) {
			continue
		}
		if job.Revision == math.MaxUint64 {
			return store.ErrCorrupt
		}
		job.State, job.Revision = TADMissed, job.Revision+1
		schedule.Jobs[i] = job
		notice := tadMissedNotice(schedule, i+1, now)
		schedule.Jobs[i].Notice, changed = notice.ID, true
		if err := b.inbox(notice, "inbox.created"); err != nil {
			return err
		}
	}
	if changed {
		b.add(ns, id, schedule)
	}
	return nil
}

// ReconcileTAD scans only genuine per-task receipts. A startup cutoff is
// preserved by the caller until the sweep succeeds; ordinary ticks pass zero.
func (l *Local) ReconcileTAD(ctx context.Context, startup time.Time, cfg config.Config) error {
	for after := ""; ctx.Err() == nil; {
		rows, err := l.db.Scan(taskDelivery, after, MaxPageSize)
		if err != nil || len(rows) == 0 {
			return err
		}
		for _, row := range rows {
			owner, task, ok := splitTADReceiptKey(row.Key)
			if !ok {
				return store.ErrCorrupt
			}
			now := l.now().UTC()
			if err := l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
				current, _, err := readTask(view, owner, task)
				if err != nil {
					return nil, nil, err
				}
				control, _, err := readProjectExecution(view, owner)
				if err != nil {
					return nil, nil, err
				}
				plan, err := readTADPlanHead(view, owner, task)
				if err != nil {
					return nil, nil, err
				}
				source, err := readTADSource(view, current)
				if err != nil {
					return nil, nil, err
				}
				var batch tadBatch
				err = batch.reconcile(view, current, plan, source, control, cfg.TADOffsets(owner), now, startup)
				return batch.changes, batch.events, err
			}); err != nil {
				return err
			}
			after = row.Key
		}
	}
	return ctx.Err()
}
