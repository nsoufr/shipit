package tracking

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/store"
)

func TestDeliveryProofFencesHistoricalNumericAcceptance(t *testing.T) {
	f := newDeliveryFixture(t)
	task, pull := f.task(t, 17)
	f.accept(t, fixtureDeliveryScript, nil)
	run := f.launch(t, task, pull)
	result := f.result()
	require(t, f.local.FinishDelivery(run, true, "", &result))
	f.accept(t, "#!/bin/sh\n# replacement\n", nil)

	namespace := probeVersions + string(task.ProjectID)
	observed := false
	proof, err := ReadDeliveryProof(task.ProjectID, task.ID, func(ns, key string) ([]byte, error) {
		observed = observed || ns == namespace && key == "1"
		return f.db.Get(ns, key)
	})
	require(t, err)
	assertEqual(t, proof.PrerequisiteID, task.ID)
	if !observed {
		t.Error("the supplied getter did not fence the historical numeric acceptance")
	}
	damageDeliveryFixture(t, f.db, namespace, "1", nil)
	proof, err = ReadDeliveryProof(task.ProjectID, task.ID, f.db.Get)
	if err == nil && proof.PrerequisiteID == task.ID {
		t.Fatal("historical proof survived loss of the original numeric acceptance")
	}
}

func TestDeliveryLateGrandparentWritesOnlyMissingAggregate(t *testing.T) {
	f := newDeliveryFixture(t)
	task, pull := f.task(t, 17)
	parent := createTask(t, f.local, task.ProjectID)
	ancestor := createTask(t, f.local, task.ProjectID)
	require(t, f.local.AttachTask(task.ProjectID, task.ID, parent.ID))
	f.accept(t, fixtureDeliveryScript, nil)
	run := f.launch(t, task, pull)
	result := f.result()
	result.ActualAt = *f.now
	require(t, f.local.FinishDelivery(run, true, "", &result))
	initial := f.state(t, parent)
	require(t, f.local.AttachTask(task.ProjectID, parent.ID, ancestor.ID))

	for range 2 {
		*f.now = f.now.Add(deliveryEnrichmentRetry)
		next, err := f.reservations.BeginDelivery(task.ProjectID, task.ID, pull)
		require(t, err)
		assertEqual(t, next.Attempt.ID, RunID(""))
	}
	assertEqual(t, f.state(t, ancestor).Aggregate, true)
	assertEqual(t, f.state(t, parent), initial)
	events, err := f.db.Events(0, 1000)
	require(t, err)
	count := 0
	for _, event := range events {
		if event.Namespace == aggregateDelivery {
			count++
		}
	}
	assertEqual(t, count, 2)
}

func TestDeliveryReservationPreservesPeerAndFencesSubject(t *testing.T) {
	f := newDeliveryFixture(t)
	f.reservations = f.local.Reservations(reservationSettings(t, `{"version":1,"project_concurrency":2,"global_concurrency":2}`))
	task, pull := f.task(t, 17)
	peer, _ := f.task(t, 18)
	waiting, _ := f.task(t, 19)
	f.accept(t, fixtureDeliveryScript, nil)
	run := f.launch(t, task, pull)
	current, err := f.local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	_, err = f.reservations.Reserve(task.ProjectID, task.ID, current.Revision)
	if !errors.Is(err, ErrConflict) {
		t.Errorf("same-subject reservation returned %v", err)
	}
	peer, err = f.local.GetTask(peer.ProjectID, peer.ID)
	require(t, err)
	takeReservation(t, f.reservations, peer)
	waiting, err = f.local.GetTask(waiting.ProjectID, waiting.ID)
	require(t, err)
	_, err = f.reservations.Reserve(waiting.ProjectID, waiting.ID, waiting.Revision)
	if !errors.Is(err, ErrReservationCapacity) {
		t.Errorf("reservation beyond effective capacity returned %v", err)
	}
	require(t, f.local.FinishDelivery(run, true, "", nil))
	takeReservation(t, f.reservations, waiting)
}

func TestDeliveryResolvesOnlyReviewedGapTargets(t *testing.T) {
	const workerGap = "Worker rollout and revision could not be determined during investigation."
	for _, name := range []string{"legacy", "stale classification", "missing", "wrong target", "wrong revision", "extra", "contradictory scope", "confirmed"} {
		t.Run(name, func(t *testing.T) {
			f := newDeliveryFixture(t)
			task, pull := f.task(t, 17)
			f.accept(t, fixtureDeliveryScript, func(c *ProbeCandidate) {
				c.Services, c.Environments = []string{"api"}, []string{"prod"}
				if name == "legacy" {
					c.GapRequirements = nil
					return
				}
				if name == "contradictory scope" {
					c.Services = append(c.Services, "worker")
					c.Environments = append(c.Environments, "staging")
				}
				c.Gaps = append(c.Gaps, workerGap)
				requirement := ProbeGapRequirement{Index: 2, Gap: workerGap, Kind: ProbeGapRequiredTarget, Service: "worker", Environment: "prod"}
				if name == "stale classification" {
					requirement.Gap = "Another earlier gap."
				}
				c.GapRequirements = append(c.GapRequirements, requirement)
			})
			run := f.launch(t, task, pull)
			result := f.result()
			if name != "missing" {
				result.GapResolutions = []DeliveryGapResolution{{Index: 2, Service: "worker", Environment: "prod", Revision: f.merge,
					Evidence: []string{"worker controller confirms production revision"}}}
			}
			switch name {
			case "wrong target":
				result.GapResolutions[0].Service = "api"
			case "wrong revision":
				result.GapResolutions[0].Revision = strings.Repeat("a", 40)
			case "contradictory scope":
				result.Targets = []DeliveryTarget{
					{Service: "api", Environment: "prod", State: DeliveryDeployed, Revision: f.merge, Evidence: []string{"api in production"}},
					{Service: "api", Environment: "staging", State: "not_applicable", Evidence: []string{"api has no staging"}},
					{Service: "worker", Environment: "prod", State: "not_applicable", Evidence: []string{"worker has no production"}},
					{Service: "worker", Environment: "staging", State: DeliveryDeployed, Revision: f.merge, Evidence: []string{"worker in staging"}},
				}
			case "extra":
				extra := result.GapResolutions[0]
				extra.Index = 3
				result.GapResolutions = append(result.GapResolutions, extra)
			}
			require(t, f.local.FinishDelivery(run, true, "", &result))
			state := f.state(t, task)
			if name != "confirmed" {
				assertEqual(t, state.State, DeliveryUnknown)
				assertEqual(t, state.Reason, "deployment-gaps-unresolved")
				return
			}
			assertEqual(t, state.State, DeliveryDeployed)
			proof, err := ReadDeliveryProof(task.ProjectID, task.ID, f.db.Get)
			require(t, err)
			assertEqual(t, proof.PrerequisiteID, task.ID)

			// A stored positive receipt must still agree with the attempt's scoped evidence.
			stored, err := readDeliveryAttempt(f.db, run.ID)
			require(t, err)
			stored.Result.GapResolutions = nil
			raw, err := json.Marshal(stored)
			require(t, err)
			damageDeliveryFixture(t, f.db, deliveryRuns, string(run.ID), raw)
			proof, err = ReadDeliveryProof(task.ProjectID, task.ID, f.db.Get)
			require(t, err)
			assertEqual(t, proof.PrerequisiteID, TaskID(""))
		})
	}
}

func TestDeliveryRejectsMalformedGapEvidence(t *testing.T) {
	valid := DeliveryGapResolution{Index: 1, Service: "worker", Environment: "prod",
		Revision: strings.Repeat("e", 40), Evidence: []string{"verified worker rollout"}}
	for _, malformed := range [][]DeliveryGapResolution{
		{valid, valid}, {{Index: 0}}, {{Index: 13}}, {{Index: 1, Service: "worker", Environment: "prod", Revision: valid.Revision}},
		{{Index: 1, Service: "worker", Environment: "prod", Revision: valid.Revision, Evidence: []string{"\t"}}},
	} {
		raw, err := json.Marshal(DeliveryResult{State: DeliveryUnknown, GapResolutions: malformed})
		require(t, err)
		if _, err := DecodeDeliveryResult(raw); !errors.Is(err, ErrInvalid) {
			t.Fatalf("malformed gap evidence was decoded: %+v, %v", malformed, err)
		}
	}

	candidate := fixtureProbeCandidate(fixtureDeliveryScript)
	caveat := ProbeGapRequirement{Index: 1, Gap: candidate.Gaps[0], Kind: ProbeGapRuntimeUntested}
	for _, malformed := range [][]ProbeGapRequirement{
		{caveat, caveat},
		{{Index: 0}}, {{Index: 13}}, {{Index: 1, Kind: ProbeGapRuntimeUntested}},
		{{Index: 1, Gap: caveat.Gap, Kind: "invented"}},
		{{Index: 1, Gap: caveat.Gap, Kind: ProbeGapRuntimeUntested, Service: "worker"}},
		{{Index: 1, Gap: caveat.Gap, Kind: ProbeGapRequiredTarget, Service: "worker"}},
	} {
		candidate.GapRequirements = malformed
		if candidate.Valid() {
			t.Fatalf("malformed gap requirement was accepted: %+v", malformed)
		}
	}
}

func TestDeliveryReservationSnapshotsAbsentDeliveryClaim(t *testing.T) {
	f := newDeliveryFixture(t)
	f.reservations = f.local.Reservations(reservationSettings(t, `{"version":1,"project_concurrency":2,"global_concurrency":2}`))
	task, pull := f.task(t, 17)
	f.accept(t, fixtureDeliveryScript, nil)
	current, err := f.local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	limits, err := f.reservations.limits(task.ProjectID)
	require(t, err)
	var admission reservationAdmission
	require(t, f.db.ReadRecords(func(view store.RecordView) error {
		control, conditions, err := readProjectExecution(view, task.ProjectID)
		if err != nil {
			return err
		}
		admission, err = readReservationAdmission(view, control, current, conditions, limits)
		return err
	}))
	run := f.launch(t, task, pull)
	_, err = f.reservations.publishAdmission(admission)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale admission published after delivery claimed the subject: %v", err)
	}
	require(t, f.local.FinishDelivery(run, true, "", nil))
}

func TestDeliverySelectionContinuesPastOwnedSubject(t *testing.T) {
	f := newDeliveryFixture(t)
	f.reservations = f.local.Reservations(reservationSettings(t, `{"version":1,"project_concurrency":2,"global_concurrency":2}`))
	task, pull := f.task(t, 17)
	peer, _ := f.task(t, 18)
	f.task(t, 19)
	task, err := f.local.GetTask(task.ProjectID, task.ID)
	require(t, err)
	task, err = f.local.UpdateTask(task.ProjectID, task.ID, task.Revision, TaskDraft{Title: task.Title, Priority: P1})
	require(t, err)
	peer, err = f.local.GetTask(peer.ProjectID, peer.ID)
	require(t, err)
	peer, err = f.local.UpdateTask(peer.ProjectID, peer.ID, peer.Revision, TaskDraft{Title: peer.Title, Priority: P2})
	require(t, err)
	f.accept(t, fixtureDeliveryScript, nil)

	run := f.launch(t, task, pull)
	claim, selected, err := f.reservations.SelectQA(task.ProjectID, ReadDeliveryProof, nil)
	require(t, err)
	if !selected || claim.TaskID != peer.ID {
		t.Fatalf("expected ready peer %s while %s had delivery ownership, got %+v", peer.ID, task.ID, claim)
	}

	other := projectID(2)
	createProject(t, f.local, other)
	enableEligibilityProject(t, f.local, other)
	next := createTask(t, f.local, other)
	_, err = f.reservations.Reserve(other, next.ID, next.Revision)
	assertError(t, err, ErrReservationCapacity)
	require(t, f.local.FinishDelivery(run, true, "", nil))
	takeReservation(t, f.reservations, next)
}

func TestDeliverySelectionRejectsBrokenOwnershipIndex(t *testing.T) {
	f := newDeliveryFixture(t)
	task, _ := f.task(t, 17)
	damageDeliveryFixture(t, f.db, deliveryActive, string(task.ProjectID), []byte("run_00000000000000000000000000000001"))
	_, selected, err := f.reservations.SelectQA(task.ProjectID, ReadDeliveryProof, nil)
	assertEqual(t, selected, false)
	assertError(t, err, store.ErrCorrupt)
}

func TestDeliveryDoesNotAggregateThroughStoppedParent(t *testing.T) {
	f := newDeliveryFixture(t)
	task, pull := f.task(t, 17)
	parent := createTask(t, f.local, task.ProjectID)
	ancestor := createTask(t, f.local, task.ProjectID)
	require(t, f.local.AttachTask(task.ProjectID, task.ID, parent.ID))
	require(t, f.local.AttachTask(task.ProjectID, parent.ID, ancestor.ID))
	parent, err := f.local.GetTask(task.ProjectID, parent.ID)
	require(t, err)
	decide(t, f.local, parent, Stop, PlanVersion{})

	f.accept(t, fixtureDeliveryScript, nil)
	run := f.launch(t, task, pull)
	result := f.result()
	require(t, f.local.FinishDelivery(run, true, "", &result))
	assertEqual(t, f.state(t, task).State, DeliveryDeployed)
	for _, blocked := range []Task{parent, ancestor} {
		proof, err := ReadDeliveryProof(task.ProjectID, blocked.ID, f.db.Get)
		require(t, err)
		assertEqual(t, proof.PrerequisiteID, TaskID(""))
		raw, err := f.db.Get(aggregateDelivery, buildIndexKey(task.ProjectID, blocked.ID))
		require(t, err)
		assertEqual(t, raw == nil, true)
	}
}
