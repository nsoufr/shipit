package tracking

import (
	"errors"
	"math"

	"github.com/contribyard/shipit/internal/store"
)

// QABaseRecovery records the successful review baseline and re-observed
// upstream subject that required an explicit same-head QA retry.
type QABaseRecovery struct {
	Baseline QAStageRef    `json:"baseline"`
	Previous QAPullSubject `json:"previous"`
	Current  QAPullSubject `json:"current"`
}

func (p QABaseRecovery) valid(pr PRRevision) bool {
	return p.Baseline.valid() && p.Previous.valid() && p.Current.valid() &&
		p.Previous.revision() == pr && p.Previous.Pull == p.Current.Pull && p.Previous.ID == p.Current.ID &&
		p.Previous.Head == p.Current.Head && p.Previous.Base != p.Current.Base
}

func (l *Local) qaRecoveryConditions(task Task, proof QABaseRecovery) ([]store.Condition, error) {
	if task.Phase != PhaseQA || task.Status != StatusRunning || task.Revision >= math.MaxUint64-1 {
		return nil, ErrTransition
	}
	var observed eligibilityRecords
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		baseline, err := readLatestQABaseline(&observed, task.ProjectID, task.ID)
		if err != nil {
			return err
		}
		if baseline.Outcome != QABaselineSucceeded || !baseline.matches(task) ||
			baseline.stageRef() != proof.Baseline || baseline.Subject != proof.Previous {
			return ErrConflict
		}
		review, err := readLatestQAStage(&observed, task.ProjectID, task.ID, true)
		if err != nil {
			return err
		}
		pending, err := pendingSpecializedQA(&observed, task.ProjectID, task.ID)
		if err != nil {
			return err
		}
		if pending || review.RunID != "" && review.Outcome == "" {
			return ErrConflict
		}
		if err := checkQAOwnership(&observed, task); err != nil {
			return err
		}
		return checkTerminalQAStage(&observed, baseline)
	})
	return observed.conditions, err
}

func checkQAOwnership(db recordGetter, task Task) error {
	_, err := readActiveReservation(db, task.ProjectID, task.ID)
	if !errors.Is(err, ErrNotFound) {
		return errors.Join(ErrConflict, err)
	}
	native, err := readNativeSession(db, task.ProjectID, task.ID)
	if err != nil {
		return err
	}
	if native != nil && native.Held() {
		return ErrConflict
	}
	return nil
}

func checkTerminalQAStage(db recordGetter, row QABaseline) error {
	run, binding, err := readRun(db, row.ProjectID, row.RunID)
	if err != nil {
		return err
	}
	if !run.qaStage() || run.QACorrectness != row.correctness() || run.QASpecialized != row.Specialized.Kind ||
		run.TaskID != row.TaskID || binding.claim.Revision != 2 {
		return store.ErrCorrupt
	}
	if row.Report == (InboxArtifactRef{}) {
		return nil
	}
	if row.Report != (InboxArtifactRef{ID: ArtifactID(run.ClaimID), Version: 1}) {
		return store.ErrCorrupt
	}
	if err := checkQAArtifact(db, run, row.Report); err != nil {
		return errors.Join(store.ErrCorrupt, err)
	}
	return nil
}

func (l *Local) qaFailedDecisionConditions(task Task, action DecisionAction) ([]store.Condition, error) {
	var observed eligibilityRecords
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		baseline, err := readLatestQABaseline(&observed, task.ProjectID, task.ID)
		if err != nil || !baseline.matches(task) {
			return err
		}
		if err := checkQAOwnership(&observed, task); err != nil || action != Repair {
			return err
		}
		build, err := readLatestBuild(&observed, task)
		if err != nil {
			return err
		}
		subject := baseline.Subject
		if build.Outcome != BuildReady || !eligibleBuildPublication(build) || build.CurrentPull.Revision(build.SCM.Repository) != task.PR ||
			build.CurrentPull.ID != subject.ID || build.CurrentPull.Branch != subject.Head.Branch ||
			build.SCM.Repository != subject.Head.Repository {
			return ErrTransition
		}
		return nil
	})
	return observed.conditions, err
}
