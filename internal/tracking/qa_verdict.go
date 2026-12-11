package tracking

import (
	json "encoding/json/v2"
	"errors"
	"fmt"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

const qaVerdictNamespace = "execution.qa_verdict"

const QASourceChangedReason = "The recorded external PR context changed before dispatch."

var ErrQASourceChanged = fmt.Errorf("%w: %s", ErrConflict, QASourceChangedReason)

type QAVerdictOutcome string

const (
	QAVerdictPass       QAVerdictOutcome = "PASS"
	QAVerdictFindings   QAVerdictOutcome = "FINDINGS"
	QAVerdictIncomplete QAVerdictOutcome = "INCOMPLETE"
)

// QAAttempt contains terminal normalized stages for one baseline generation.
// Empty slots identify stages that did not produce terminal evidence.
type QAAttempt struct {
	Baseline    QABaseline
	Correctness QABaseline
	Specialized [len(specializedQAOrder)]QABaseline
}

func (a QAAttempt) Complete() bool {
	if a.Baseline.Outcome != QABaselineSucceeded || a.Correctness.Outcome != QACorrectnessPass {
		return false
	}
	var required QAFacets
	for i, kind := range specializedQAOrder {
		if kind.required(required) && a.Specialized[i].Outcome != QACorrectnessPass {
			return false
		}
		if kind == QAApplicability {
			required = a.Specialized[i].RequiredFacets
		}
	}
	return true
}

func (a QAAttempt) Stages() []QABaseline {
	return append([]QABaseline{a.Baseline, a.Correctness}, a.Specialized[:]...)
}

type QAVerdict struct {
	Attempt  QAAttempt
	Outcome  QAVerdictOutcome
	Observed *QAPullSubject
	Scope    scm.PublicationScope
	TokenEnv string
	Body     string
}

func (v QAVerdict) valid() bool {
	b := v.Attempt.Baseline
	if !b.valid() || b.runningStage() || len(v.Body) == 0 || len(v.Body) > 48<<10 ||
		(v.Scope == (scm.PublicationScope{})) != (v.TokenEnv == "") ||
		v.Scope != (scm.PublicationScope{}) && (v.Scope.Provider != "github" || v.Scope.AuthorID <= 0 || v.Scope.Endpoint == "") ||
		v.Observed != nil && !v.Observed.valid() {
		return false
	}
	switch v.Outcome {
	case QAVerdictPass:
		return v.Scope.AuthorID > 0 && v.Attempt.Complete() && v.Observed != nil && *v.Observed == b.Subject
	case QAVerdictFindings, QAVerdictIncomplete:
		return true
	default:
		return false
	}
}

func decodeQAVerdict(_ string, key string, raw []byte) (QAVerdict, error) {
	var v QAVerdict
	if json.Unmarshal(raw, &v, json.RejectUnknownMembers(true)) != nil || key != string(v.Attempt.Baseline.RunID) || !v.valid() {
		return QAVerdict{}, store.ErrCorrupt
	}
	return v, nil
}

func (l *Local) ListQAVerdicts(page PageRequest) (Page[QAVerdict], error) {
	return list(l.db, qaVerdictNamespace, page, func(key string) bool { return RunID(key).Valid() }, decodeQAVerdict)
}

func readQAAttempt(db recordGetter, task Task) (QAAttempt, error) {
	baseline, err := readLatestQABaseline(db, task.ProjectID, task.ID)
	if err != nil || !baseline.matches(task) || baseline.RunID == "" ||
		baseline.Outcome == "" || baseline.Outcome == QABaselineDeferred {
		return QAAttempt{}, err
	}
	attempt := QAAttempt{Baseline: baseline}
	if err := checkTerminalQAStage(db, baseline); err != nil {
		return QAAttempt{}, err
	}
	for i, namespace := range qaVerdictStageNamespaces() {
		stage, err := readLatestQARow(db, task.ProjectID, task.ID, namespace)
		if err != nil {
			return QAAttempt{}, err
		}
		if stage.BaselineRun != baseline.RunID || stage.Outcome == QABaselineDeferred {
			continue
		}
		if !stage.usesBaseline(baseline) {
			return QAAttempt{}, store.ErrCorrupt
		}
		if stage.Outcome == "" {
			return QAAttempt{}, nil
		}
		if err := checkTerminalQAStage(db, stage); err != nil {
			return QAAttempt{}, err
		}
		if i == 0 {
			attempt.Correctness = stage
		} else {
			if err := checkSpecializedDependencies(db, stage, true); err != nil {
				return QAAttempt{}, err
			}
			attempt.Specialized[i-1] = stage
		}
	}
	return attempt, nil
}

func qaVerdictStageNamespaces() [len(specializedQAOrder) + 1]string {
	namespaces := [len(specializedQAOrder) + 1]string{qaCorrectnessNamespace}
	for i, kind := range specializedQAOrder {
		namespaces[i+1] = kind.namespace()
	}
	return namespaces
}

func (l *Local) QAAttemptForVerdict(task Task) (QAAttempt, error) {
	var attempt QAAttempt
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		attempt, err = readQAAttempt(view, task)
		if err != nil || attempt.Baseline.RunID == "" || task.Status == StatusRunning && !attempt.Complete() {
			attempt = QAAttempt{}
			return err
		}
		_, _, err = read(view, qaVerdictNamespace, string(attempt.Baseline.RunID), decodeQAVerdict)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		attempt = QAAttempt{}
		return err
	})
	return attempt, err
}

func (l *Local) RecordQAVerdict(task Task, verdict QAVerdict) error {
	if task.FlowCard || !verdict.valid() || verdict.Attempt.Baseline.ProjectID != task.ProjectID || verdict.Attempt.Baseline.TaskID != task.ID ||
		!verdict.Attempt.Baseline.matches(task) || !qaVerdictPosition(task, false, verdict.Outcome) {
		return ErrInvalid
	}
	var changes []store.Change
	var events []store.NewEvent
	conditions, err := l.qaVerdictConditions(task.ProjectID, task.ID, func(db *eligibilityRecords, current Task) error {
		if current.Revision != task.Revision {
			return ErrConflict
		}
		return checkVerdictAuthority(db, task, verdict)
	})
	if err != nil {
		return err
	}
	if task.Status == StatusRunning {
		step := ReportQAIncomplete
		if verdict.Outcome == QAVerdictPass {
			step = ReportQAPass
		}
		change, audit, err := l.buildTaskWrite(task, []WorkflowStep{step}, task.PR)
		if err != nil {
			return err
		}
		changes, events = append(changes, change), append(events, audit...)
	}
	if verdict.Outcome != QAVerdictPass {
		change, event, err := l.qaVerdictInbox(task, verdict)
		if err != nil {
			return err
		}
		conditions = append(conditions, store.Condition{Namespace: change.Namespace, Key: change.Key})
		changes, events = append(changes, change), append(events, event)
	}
	raw, err := json.Marshal(verdict)
	if err != nil {
		return err
	}
	key := string(verdict.Attempt.Baseline.RunID)
	conditions = append(conditions, store.Condition{Namespace: qaVerdictNamespace, Key: key})
	changes = append(changes, store.Change{Namespace: qaVerdictNamespace, Key: key, Value: raw})
	return l.db.WriteIf(conditions, changes, append(events, store.NewEvent{Namespace: qaVerdictNamespace, Data: raw}))
}

func qaVerdictPosition(task Task, recorded bool, outcome QAVerdictOutcome) bool {
	if task.Stopped {
		return false
	}
	if recorded && outcome == QAVerdictPass {
		return task.Phase == PhaseShip && task.Status == StatusWaitingForUser
	}
	return task.Phase == PhaseQA && (task.Status == StatusFailed && outcome != QAVerdictPass || !recorded && task.Status == StatusRunning && outcome != QAVerdictFindings)
}

func (l *Local) qaVerdictConditions(owner project.ID, id TaskID, inspect func(*eligibilityRecords, Task) error) ([]store.Condition, error) {
	var observed eligibilityRecords
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		task, _, err := readTask(&observed, owner, id)
		if err != nil {
			return err
		}
		return inspect(&observed, task)
	})
	return observed.conditions, err
}

func checkVerdictAuthority(db *eligibilityRecords, task Task, verdict QAVerdict) error {
	if err := checkQAOwnership(db, task); err != nil {
		return err
	}
	current, _, err := readEligibilitySubjects(db, task, Reservation{})
	if err != nil {
		return err
	}
	if !current {
		return ErrConflict
	}
	attempt, err := readQAAttempt(db, task)
	if err != nil {
		return err
	}
	if attempt != verdict.Attempt {
		return ErrConflict
	}
	if verdict.Outcome == QAVerdictPass {
		if err := checkPRObservation(db, task, verdict.Attempt.Baseline.Subject); err != nil {
			return err
		}
	}
	return checkQAIntakeAuthority(db, task, verdict)
}

func checkQAIntakeAuthority(db recordGetter, task Task, verdict QAVerdict) error {
	if verdict.Outcome != QAVerdictPass {
		return nil
	}
	_, gaps, err := externalReviewSource(db, task, verdict.Attempt.Baseline.Subject)
	if err != nil {
		return err
	}
	if len(gaps) != 0 {
		return ErrQASourceChanged
	}
	return nil
}

// CheckQAIntakeDelivery avoids a provider preflight for a known change to
// external requirements. The dispatch transaction rechecks the same fact.
func (l *Local) CheckQAIntakeDelivery(verdict QAVerdict) error {
	return l.db.ReadRecords(func(view store.RecordView) error {
		baseline := verdict.Attempt.Baseline
		task, _, err := readTask(view, baseline.ProjectID, baseline.TaskID)
		if err != nil {
			return err
		}
		if !qaVerdictPosition(task, true, verdict.Outcome) || !baseline.matches(task) {
			return nil
		}
		return checkQAIntakeAuthority(view, task, verdict)
	})
}

func (l *Local) qaVerdictInbox(task Task, verdict QAVerdict) (store.Change, store.NewEvent, error) {
	at, err := l.executionMutationTime()
	if err != nil {
		return store.Change{}, store.NewEvent{}, err
	}
	kind := InboxIntegrationFailure
	if verdict.Outcome == QAVerdictFindings {
		kind = InboxFindings
	}
	draft := InboxDraft{TaskID: task.ID, Kind: kind,
		Message:    "Combined QA returned " + string(verdict.Outcome) + " for the pinned review. See the recorded stage evidence.",
		ActionHint: "Review the evidence, then use shipit task decision retry-qa or shipit task decision stop with the current task revision, plan and PR.",
		Provenance: Provenance{Source: SourceUnknown, Author: "Shipit QA verdict", Reference: string(verdict.Attempt.Baseline.RunID)}}
	for _, stage := range verdict.Attempt.Stages() {
		if stage.Report != (InboxArtifactRef{}) {
			draft.Artifacts = append(draft.Artifacts, stage.Report)
		}
	}
	entry := InboxEntry{ID: InboxID(newID()), ProjectID: task.ProjectID, InboxDraft: draft, Revision: 1, CreatedAt: at, UpdatedAt: at}
	return inboxWrite(entry, "inbox.created")
}
