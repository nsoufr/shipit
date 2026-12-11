package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"slices"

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
			!slices.Equal(tadGaps(s.Source, plan, delivery.environments), s.Gaps) {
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
