package tracking

import (
	"errors"

	"github.com/contribyard/shipit/internal/store"
)

func correctnessReady(db recordGetter, task Task, baseline QABaseline) (bool, error) {
	if baseline.Outcome != QABaselineSucceeded || !baseline.matches(task) {
		return false, nil
	}
	review, err := readLatestQAStage(db, task.ProjectID, task.ID, true)
	if err != nil {
		return false, err
	}
	return review.RunID == "" || review.Outcome != "" &&
		(review.Outcome == QABaselineDeferred || review.BaselineRun != baseline.RunID), nil
}

func (b QABaseline) usesBaseline(baseline QABaseline) bool {
	return baseline.Outcome == QABaselineSucceeded && baseline.TaskID == b.TaskID &&
		baseline.RunID == b.BaselineRun && baseline.Report == b.BaselineReport &&
		baseline.Repository == b.Repository && baseline.Subject == b.Subject &&
		baseline.Plan == b.Plan && baseline.Split == b.Split && baseline.DecisionVersion == b.DecisionVersion &&
		baseline.PRHeadRevision == b.PRHeadRevision
}

func checkCorrectnessBaseline(db recordGetter, task Task, spec QABaselineSpec) error {
	baseline, err := readLatestQABaseline(db, task.ProjectID, task.ID)
	subject := QABaseline{QABaselineSpec: spec, TaskID: task.ID}
	if err != nil || !baseline.matches(task) || !subject.usesBaseline(baseline) {
		return errors.Join(ErrConflict, err)
	}
	run, binding, err := readRun(db, task.ProjectID, baseline.RunID)
	if err != nil || !run.QABaseline || run.TaskID != task.ID || binding.claim.Revision != 2 ||
		baseline.Report.ID != ArtifactID(run.ClaimID) {
		return errors.Join(store.ErrCorrupt, err)
	}
	artifact, _, err := readArtifactVersion(db, run.ProjectID, run.TaskID, baseline.Report.ID, baseline.Report.Version)
	if err != nil || artifact.Title != qaBaselineTitle || artifact.Provenance != buildEvidenceProvenance(run) {
		return errors.Join(store.ErrCorrupt, err)
	}
	return nil
}

func bindCorrectnessBaseline(db recordGetter, task Task, spec QABaselineSpec) error {
	baseline, err := readLatestQABaseline(db, task.ProjectID, task.ID)
	if err != nil {
		return err
	}
	ready, err := correctnessReady(db, task, baseline)
	if err != nil || !ready {
		return errors.Join(ErrConflict, err)
	}
	return checkCorrectnessBaseline(db, task, spec)
}
