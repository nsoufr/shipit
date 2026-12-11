package tracking

import (
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/store"
)

func TestArchivedQARunsRetainStageBindings(t *testing.T) {
	db := openLegacyFixtureDB(t, legacyQADB)
	l := NewLocal(db, func() time.Time { return fixtureTime })
	projects, err := l.ListProjects(PageRequest{})
	require(t, err)
	assertEqual(t, len(projects.Items), 1)
	owner := projects.Items[0].ID
	runs, err := l.ListRuns(owner, PageRequest{})
	require(t, err)
	assertEqual(t, len(runs.Items), 3)
	got := make(map[QASpecializedKind]RunID)
	for _, run := range runs.Items {
		loaded, err := l.GetRun(owner, run.ID)
		require(t, err)
		assertEqual(t, loaded, run)
		assertEqual(t, loaded.qaStage(), true)
		if run.QASpecialized != "" {
			got[run.QASpecialized] = run.ID
		}
	}
	id := got[QAApplicability]
	assertEqual(t, id.Valid(), true)
	row, err := readQARow(db, owner, id, QAApplicability.namespace())
	require(t, err)
	artifact, _, err := readArtifactVersion(db, owner, row.TaskID, row.Report.ID, row.Report.Version)
	require(t, err)
	assertEqual(t, artifact.ID, row.Report.ID)
	// The audit remains intact when a linked stage row is damaged. Reject
	// the broken run reader result instead of inventing replacement evidence.
	replaceEligibilityRow(t, db, qaCorrectnessNamespace, string(row.Specialized.Correctness.Run), nil)
	_, err = l.GetRun(owner, id)
	assertError(t, err, store.ErrCorrupt)
}

func TestArchivedQARowRejectsContradictoryStageData(t *testing.T) {
	db := openLegacyFixtureDB(t, legacyQADB)
	l := NewLocal(db, func() time.Time { return fixtureTime })
	projects, err := l.ListProjects(PageRequest{})
	require(t, err)
	owner := projects.Items[0].ID
	runs, err := l.ListRuns(owner, PageRequest{})
	require(t, err)
	for _, run := range runs.Items {
		row, err := readRunQAStage(db, run)
		require(t, err)
		assertEqual(t, row.ProjectID, owner)
		assertEqual(t, row.RunID, run.ID)
		if run.QACorrectness {
			for _, damage := range []QABaselineOutcome{QABaselineSucceeded, "unknown"} {
				bad := row
				bad.Outcome = damage
				assertEqual(t, bad.valid(), false)
			}
			bad := row
			bad.BaselineReport.Version++
			assertEqual(t, bad.valid(), false)
			replaceEligibilityRow(t, db, qaCorrectnessNamespace, string(run.ID), tadRaw(t, bad))
			_, err = l.GetRun(owner, run.ID)
			assertError(t, err, store.ErrCorrupt)
			replaceEligibilityRow(t, db, qaCorrectnessNamespace, string(run.ID), tadRaw(t, row))
		} else if run.QABaseline {
			bad := row
			bad.BaselineReport = row.Report
			assertEqual(t, bad.valid(), false)
			bad = row
			bad.RequiredFacets = QAFacetAPI
			assertEqual(t, bad.valid(), false)
			bad = row
			bad.Outcome, bad.Report = QABaselineDeferred, InboxArtifactRef{}
			assertEqual(t, bad.valid(), true)
			bad.Outcome = QABaselineFailed
			assertEqual(t, bad.valid(), true)
			bad.TaskID = ""
			assertEqual(t, bad.valid(), false)
		} else {
			bad := row
			bad.Specialized.Kind = "unknown"
			assertEqual(t, bad.valid(), false)
			bad = row
			bad.RequiredFacets = QAFacetUI
			bad.Outcome = QACorrectnessFindings
			assertEqual(t, bad.valid(), false)
		}
	}
	for kind, facet := range map[QASpecializedKind]QAFacets{
		QAUIPlan: QAFacetUI, QAUIExecute: QAFacetUI, QAAPI: QAFacetAPI, QABackground: QAFacetBackground,
	} {
		assertEqual(t, kind.required(facet), true)
		assertEqual(t, kind.required(0), false)
	}
	assertEqual(t, QAApplicability.required(0), true)
}

func TestArchivedQAFacetCannotClaimAnUnrequiredProcedure(t *testing.T) {
	db := openLegacyFixtureDB(t, legacyQADB)
	l := NewLocal(db, func() time.Time { return fixtureTime })
	projects, err := l.ListProjects(PageRequest{})
	require(t, err)
	owner := projects.Items[0].ID
	runs, err := l.ListRuns(owner, PageRequest{})
	require(t, err)
	for _, run := range runs.Items {
		if run.QASpecialized != QAApplicability {
			continue
		}
		row, err := readRunQAStage(db, run)
		require(t, err)
		subject := row
		subject.Specialized.Kind = QAAPI
		subject.Specialized.Applicability = row.stageRef()
		assertError(t, checkSpecializedDependencies(db, subject), ErrConflict)
		_, err = readQARow(db, projectID(99), run.ID, QAApplicability.namespace())
		assertError(t, err, store.ErrCorrupt)
	}
}
