package tracking

import (
	"bytes"
	"compress/gzip"
	_ "embed"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"

	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"

	"github.com/contribyard/shipit/internal/store"
)

// These records were written by the previous workflow against synthetic
// providers and a fixed, nonexistent repository identity.
//
//go:embed testdata/legacy-history.db.gz
var legacyHistoryDB []byte

//go:embed testdata/legacy-qa.db.gz
var legacyQADB []byte

//go:embed testdata/legacy-history.json
var legacyHistoryJSON []byte

type legacyHistoryFixture struct {
	Task       Task
	Monitoring TADView
	Decisions  Page[HumanDecision]
	Probe      ProbeView
	local      *Local
	db         *store.Store
}

func openLegacyHistory(t *testing.T) legacyHistoryFixture {
	t.Helper()
	var f legacyHistoryFixture
	require(t, json.Unmarshal(legacyHistoryJSON, &f))
	f.db = openLegacyFixtureDB(t, legacyHistoryDB)
	f.local = NewLocal(f.db, func() time.Time { return f.Task.UpdatedAt.Add(time.Hour) })
	return f
}

func openLegacyFixtureDB(t *testing.T, archive []byte) *store.Store {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(archive))
	require(t, err)
	data, err := io.ReadAll(reader)
	require(t, err)
	require(t, reader.Close())
	path := filepath.Join(t.TempDir(), "legacy-history.db")
	require(t, os.WriteFile(path, data, 0600))
	return openFixture(t, path)
}

func TestRetiredWorkflowHistoryDecodesLegacyBoltRecords(t *testing.T) {
	f := openLegacyHistory(t)
	owner, id := f.Task.ProjectID, f.Task.ID
	task, err := f.local.GetTask(owner, id)
	require(t, err)
	assertEqual(t, task, f.Task)
	assertEqual(t, task.Delivery.State, DeliveryDeployed)
	decisions, err := f.local.ListTaskDecisions(owner, id, PageRequest{})
	require(t, err)
	assertEqual(t, decisions, f.Decisions)
	assertEqual(t, len(decisions.Items), 1)
	probe, err := f.local.ShowProbe(owner, f.Probe.ID)
	require(t, err)
	assertEqual(t, probe, f.Probe)
	view, err := f.local.InspectTAD(owner, id, f.Monitoring.Schedule.ID)
	require(t, err)
	assertEqual(t, view.Schedule, f.Monitoring.Schedule)
	assertEqual(t, view.Plan, f.Monitoring.Plan)
	assertEqual(t, view.Source, f.Monitoring.Source)
	assertEqual(t, view.Attempts, f.Monitoring.Attempts)
	assertEqual(t, len(view.Attempts), 1)
	history, err := f.local.ListTADDecisions(owner, id, view.Schedule.ID, 1, PageRequest{})
	require(t, err)
	assertEqual(t, len(history.Items), 1)
	assertEqual(t, history.Items[0].Action, TADRun)
	for _, phase := range []Phase{task.Phase, PhaseShip, PhaseTAD} {
		q := OverviewRequest{ProjectID: owner, Phase: phase}
		board, err := f.local.Overview(t.Context(), q)
		require(t, err)
		assertEqual(t, board.Matches(q), true)
		if phase == task.Phase {
			assertEqual(t, len(board.Cards), 1)
			assertEqual(t, board.Cards[0].Status, task.Status)
		} else {
			assertEqual(t, len(board.Cards), 0)
		}
	}
}

func TestArchivedDeliveryRemainsAfterFlowMoveAndRelationshipEdit(t *testing.T) {
	f := openLegacyHistory(t)
	owner, id := f.Task.ProjectID, f.Task.ID
	def := flow.Default()
	moved, err := f.local.UpdateCard(FlowView{ProjectID: owner, Definition: def}, id, f.Task.Revision,
		CardUpdate{Phase: PhaseTAD, Status: StatusBlocked, Actor: "fixture"}, false)
	require(t, err)
	child := createTask(t, f.local, owner)
	require(t, f.local.AttachTask(owner, child.ID, id))
	url := "https://example.invalid/new/pull/1"
	updated, err := f.local.UpdateTask(owner, id, moved.Task.Revision, TaskDraft{Title: moved.Task.Title, PRURL: &url})
	require(t, err)
	got, err := f.local.GetTask(owner, id)
	require(t, err)
	assertEqual(t, got.Phase, PhaseTAD)
	assertEqual(t, got.Status, StatusBlocked)
	assertEqual(t, got.PRURL, updated.PRURL)
	assertEqual(t, got.Delivery, f.Task.Delivery)
	monitoring, err := f.local.InspectTAD(owner, id, f.Monitoring.Schedule.ID)
	require(t, err)
	assertEqual(t, monitoring.Attempts, f.Monitoring.Attempts)
	assertEqual(t, monitoring.Schedule, f.Monitoring.Schedule)
}

//go:embed testdata/legacy-prepared.db.gz
var legacyPreparedDB []byte

//go:embed testdata/legacy-intended.db.gz
var legacyIntendedDB []byte

func TestRetiredMonitoringClaimRecovery(t *testing.T) {
	for _, scenario := range []struct {
		name string
		data []byte
		want RecoveryDisposition
	}{{"prepared", legacyPreparedDB, RecoveryNoLaunch}, {"launch intended", legacyIntendedDB, RecoveryUncertain}} {
		t.Run(scenario.name, func(t *testing.T) {
			db := openLegacyFixtureDB(t, scenario.data)
			rows, err := db.Scan(reservationActiveNamespace, "", 2)
			require(t, err)
			assertEqual(t, len(rows), 1)
			owner, taskID := parseReservationActiveKey(rows[0].Key)
			claim := ClaimID(rows[0].Value)
			runID := runIDForClaim(claim)
			l := NewLocal(db, func() time.Time { return fixtureTime.Add(time.Hour) })
			task, err := l.GetTask(owner, taskID)
			require(t, err)
			monitoring, err := l.InspectTAD(owner, taskID, "")
			require(t, err)
			old, err := readTADAttempt(db, owner, runID)
			require(t, err)

			require(t, l.RecoverInterruptedExecutions(t.Context()))
			receipt, err := l.GetRecoveryReceipt(owner, claim)
			require(t, err)
			assertEqual(t, receipt.Disposition, scenario.want)
			assertEqual(t, receipt.RunID, runID)
			ledger := l.Reservations(reservationSettings(t, ""))
			if scenario.want == RecoveryUncertain {
				active, err := ledger.ActiveForTask(owner, taskID)
				require(t, err)
				assertEqual(t, active.ID, claim)
				entry, err := l.GetInboxEntry(owner, receipt.InboxID)
				require(t, err)
				assertEqual(t, entry.Kind, InboxInterruptedRun)
				input := ClaimReleaseInput{RunID: runID, Actor: "fixture", Note: "Fixture process is absent.", ResolveInbox: true}
				inspected := 0
				released, release, err := l.ReleaseInterruptedClaim(owner, taskID, task.Revision, input, clearCheck(t, &inspected))
				require(t, err)
				assertEqual(t, inspected, 1)
				assertEqual(t, release.ClaimID, claim)
				assertEqual(t, released.Phase, task.Phase)
				assertEqual(t, released.Status, task.Status)
			} else {
				assertEqual(t, receipt.InboxID, InboxID(""))
			}
			_, err = ledger.ActiveForTask(owner, taskID)
			assertError(t, err, ErrNotFound)
			got, err := l.InspectTAD(owner, taskID, "")
			require(t, err)
			assertEqual(t, got.Schedule, monitoring.Schedule)
			attempt, err := readTADAttempt(db, owner, runID)
			require(t, err)
			assertEqual(t, attempt, old)
			prior := inboxEvents(t, db)
			require(t, l.RecoverInterruptedExecutions(t.Context()))
			assertEqual(t, inboxEvents(t, db), prior)
		})
	}
}

func TestArchivedDeliveryChecksReceiptScopeAndRecordIdentity(t *testing.T) {
	for _, damage := range []string{"wrong task", "malformed receipt", "malformed attempt", "missing attempt", "bad deployment fact",
		"missing numeric acceptance", "missing attempt acceptance", "wrong accepted script", "unfinished attempt"} {
		t.Run(damage, func(t *testing.T) {
			f := openLegacyHistory(t)
			owner, id := f.Task.ProjectID, f.Task.ID
			key := buildIndexKey(owner, id)
			receipt, err := deliveryRecord[deliveryReceipt](f.db, taskDelivery, key)
			require(t, err)
			attempt, err := readDeliveryAttempt(f.db, receipt.Attempt)
			require(t, err)
			switch damage {
			case "wrong task":
				receipt.Subject.Task = taskID(99)
				replaceEligibilityRow(t, f.db, taskDelivery, key, tadRaw(t, receipt))
			case "malformed receipt":
				replaceEligibilityRow(t, f.db, taskDelivery, key, []byte("malformed"))
			case "malformed attempt":
				replaceEligibilityRow(t, f.db, deliveryRuns, string(attempt.ID), []byte("malformed"))
			case "missing attempt":
				replaceEligibilityRow(t, f.db, deliveryRuns, string(attempt.ID), nil)
			case "bad deployment fact":
				replaceEligibilityRow(t, f.db, deploymentFacts, deploymentKey(owner, receipt.DeploymentID),
					tadRaw(t, deploymentFact{ID: "other-deployment", Owner: owner}))
			case "missing numeric acceptance":
				replaceEligibilityRow(t, f.db, probeVersions+string(owner), "1", nil)
			case "missing attempt acceptance":
				replaceEligibilityRow(t, f.db, probeVersions+string(owner), string(attempt.Version.RunID), nil)
			case "wrong accepted script":
				attempt.ScriptSHA = strings.Repeat("f", 64)
				replaceEligibilityRow(t, f.db, deliveryRuns, string(attempt.ID), tadRaw(t, attempt))
			case "unfinished attempt":
				attempt.Lifecycle = "launching"
				replaceEligibilityRow(t, f.db, deliveryRuns, string(attempt.ID), tadRaw(t, attempt))
			}
			_, err = f.local.GetTask(owner, id)
			assertError(t, err, store.ErrCorrupt)
		})
	}
}

func TestArchivedDeliveryAttemptAndAggregateReadWithoutLiveGraph(t *testing.T) {
	f := openLegacyHistory(t)
	owner, id := f.Task.ProjectID, f.Task.ID
	parent := createTask(t, f.local, owner)
	key := buildIndexKey(owner, parent.ID)
	archive := aggregateReceipt{Children: []TaskID{id}, ObservedAt: f.Task.Delivery.ObservedAt}
	replaceEligibilityRow(t, f.db, aggregateDelivery, key, tadRaw(t, archive))
	projected, err := f.local.GetTask(owner, parent.ID)
	require(t, err)
	assertEqual(t, projected.Delivery, DeliveryOutcome{State: DeliveryDeployed, Aggregate: true, ObservedAt: archive.ObservedAt})
	for _, children := range [][]TaskID{{}, {parent.ID}, {id, id}, {taskID(999)}} {
		bad := archive
		bad.Children = children
		replaceEligibilityRow(t, f.db, aggregateDelivery, key, tadRaw(t, bad))
		_, err = f.local.GetTask(owner, parent.ID)
		assertError(t, err, store.ErrCorrupt)
	}
	replaceEligibilityRow(t, f.db, aggregateDelivery, key, []byte("malformed"))
	_, err = f.local.GetTask(owner, parent.ID)
	assertError(t, err, store.ErrCorrupt)

	key = buildIndexKey(owner, id)
	replaceEligibilityRow(t, f.db, taskDelivery, key, nil)
	attempt, err := readLatestDelivery(f.db, key)
	require(t, err)
	original := attempt
	for _, state := range []string{"pending", "failed", "uncertain", "finished without result"} {
		attempt = original
		switch state {
		case "pending":
			attempt.Lifecycle = "prepared"
		case "failed":
			failure := *attempt.Result
			failure.State = DeliveryFailed
			attempt.Result = &failure
		case "uncertain":
			attempt.Lifecycle, attempt.Reason = "uncertain", "Lost the historical result"
		case "finished without result":
			attempt.Result = nil
		}
		replaceEligibilityRow(t, f.db, deliveryRuns, string(attempt.ID), tadRaw(t, attempt))
		task, err := f.local.GetTask(owner, id)
		require(t, err)
		switch state {
		case "pending":
			assertEqual(t, task.Delivery.State, DeliveryPending)
		case "failed":
			assertEqual(t, task.Delivery.State, DeliveryFailed)
			assertEqual(t, task.Delivery.Evidence, original.Result.Evidence[0])
		default:
			assertEqual(t, task.Delivery.State, DeliveryUnknown)
		}
	}
	replaceEligibilityRow(t, f.db, deliveryLatest, key, []byte("missing"))
	_, err = f.local.GetTask(owner, id)
	assertError(t, err, store.ErrCorrupt)
	replaceEligibilityRow(t, f.db, deliveryLatest, buildIndexKey(owner, parent.ID), []byte(attempt.ID))
	replaceEligibilityRow(t, f.db, aggregateDelivery, buildIndexKey(owner, parent.ID), nil)
	_, err = f.local.GetTask(owner, parent.ID)
	assertError(t, err, store.ErrCorrupt)
}

func TestArchivedDeliveryCannotPromoteUnclassifiedEvidence(t *testing.T) {
	f := openLegacyHistory(t)
	owner, id := f.Task.ProjectID, f.Task.ID
	key := buildIndexKey(owner, id)
	attempt, err := readLatestDelivery(f.db, key)
	require(t, err)
	probe := f.Probe.ProbeRun
	probe.Candidate.GapRequirements = nil
	probe.Digest = probe.candidateDigest()
	attempt.Version.Digest = probe.Digest
	replaceEligibilityRow(t, f.db, probeRuns+string(owner), string(probe.ID), tadRaw(t, probe))
	replaceEligibilityRow(t, f.db, probeVersions+string(owner), "1", tadRaw(t, attempt.Version))
	replaceEligibilityRow(t, f.db, probeVersions+string(owner), string(probe.ID), tadRaw(t, attempt.Version))
	replaceEligibilityRow(t, f.db, deliveryRuns, string(attempt.ID), tadRaw(t, attempt))
	task, err := f.local.GetTask(owner, id)
	require(t, err)
	assertEqual(t, task.Delivery.State, DeliveryUnknown)
	assertEqual(t, task.Delivery.Attempt, attempt.ID)
	assertEqual(t, task.Delivery.DeploymentID, "")
}
