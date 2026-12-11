package tracking

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"io"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

const (
	qaCorrectnessNamespace = "execution.qa_correctness"
	qaCorrectnessIndex     = "execution.qa_correctness.latest"
	qaCorrectnessActor     = "Shipit QA correctness"
	qaCorrectnessTitle     = "Independent QA correctness evidence"
	qaBaselineNamespace    = "execution.qa_baselines"
	qaBaselineIndex        = "execution.qa_baselines.latest"
	qaBaselineActor        = "Shipit QA baseline"
	qaBaselineTitle        = "Repository QA baseline evidence"
)

type QABaselineOutcome string

const (
	QABaselineSucceeded   QABaselineOutcome = "succeeded"
	QABaselineFailed      QABaselineOutcome = "failed"
	QABaselineIncomplete  QABaselineOutcome = "incomplete"
	QABaselineSuperseded  QABaselineOutcome = "superseded"
	QABaselineDeferred    QABaselineOutcome = "deferred"
	QACorrectnessPass     QABaselineOutcome = "pass"
	QACorrectnessFindings QABaselineOutcome = "findings"
)

// QAPullSubject pins both sides of the upstream PR, including a fork's identity.
type QAPullSubject struct {
	Pull scm.PullRequest
	ID   int64
	Head scm.PublicationRevision
	Base scm.PublicationRevision
}

func (p QAPullSubject) revision() PRRevision {
	return (BuildPull{Number: p.Pull.Number, Head: p.Head.SHA}).Revision(p.Pull.Repository)
}

func (p QAPullSubject) valid() bool {
	sameName := p.Head.Repository.Owner == p.Base.Repository.Owner && p.Head.Repository.Name == p.Base.Repository.Name
	return p.Pull.Number > 0 && p.ID > 0 && p.Pull.Repository == p.Base.Repository &&
		p.Base.Repository.ValidPublicationRepository() && p.Head.Repository.ValidPublicationRepository() &&
		sameName == (p.Head.Repository.ID == p.Base.Repository.ID) &&
		scm.ValidBranch(p.Head.Branch) && scm.ValidBranch(p.Base.Branch) &&
		validBuildOID(p.Head.SHA) && validBuildOID(p.Base.SHA)
}

type QABaselineSpec struct {
	Route           config.Route
	Repository      ProjectRepository
	Subject         QAPullSubject
	Plan            PlanVersion
	Split           SplitOrigin
	DecisionVersion uint64
	PRHeadRevision  uint64            `json:"pr_head_revision,omitempty"`
	BaselineRun     RunID             `json:"baseline_run,omitempty"`
	BaselineReport  InboxArtifactRef  `json:"baseline_report,omitzero"`
	Specialized     QASpecializedSpec `json:"specialized,omitzero"`
}

func (s QABaselineSpec) correctness() bool { return s.BaselineRun != "" && s.Specialized.Kind == "" }

func (s QABaselineSpec) runningStage() bool { return s.BaselineRun != "" }

func (s QABaselineSpec) namespace() string {
	if s.Specialized.Kind != "" {
		return s.Specialized.Kind.namespace()
	}
	if s.correctness() {
		return qaCorrectnessNamespace
	}
	return qaBaselineNamespace
}

func (s QABaselineSpec) adapter() string {
	return (BuildSpec{Route: s.Route}).adapter()
}

type QABaseline struct {
	QABaselineSpec
	ProjectID      project.ID
	TaskID         TaskID
	RunID          RunID
	Outcome        QABaselineOutcome
	Report         InboxArtifactRef
	RequiredFacets QAFacets `json:",omitempty"`
}

func (b QABaseline) valid() bool {
	if !b.ProjectID.Valid() || !b.TaskID.Valid() || !b.RunID.Valid() || !b.Repository.Valid() ||
		b.Repository.ProjectID != b.ProjectID || !b.Subject.valid() || !b.Plan.Valid() ||
		b.Split != (SplitOrigin{}) && !b.Split.Valid() ||
		b.Route.Harness != config.Codex && b.Route.Harness != config.ClaudeCode ||
		b.Report != (InboxArtifactRef{}) && (!b.Report.ID.Valid() || b.Report.Version != 1) {
		return false
	}
	if b.Specialized.Kind != "" {
		if !b.Specialized.valid(b.RunID) || !b.runningStage() || b.BaselineRun == b.Specialized.Correctness.Run ||
			b.BaselineRun == b.Specialized.Applicability.Run || b.BaselineRun == b.Specialized.UIPlan.Run ||
			b.Specialized.Kind != QAApplicability && b.RequiredFacets != 0 ||
			b.RequiredFacets & ^(QAFacetUI|QAFacetAPI|QAFacetBackground) != 0 ||
			b.RequiredFacets != 0 && b.Outcome != QACorrectnessPass ||
			b.Specialized.Kind == QAApplicability && b.Outcome == QACorrectnessFindings ||
			b.Specialized.Kind == QAUIPlan && b.Outcome == QACorrectnessFindings {
			return false
		}
	} else if b.Specialized != (QASpecializedSpec{}) || b.RequiredFacets != 0 {
		return false
	}
	if b.runningStage() {
		if !b.BaselineRun.Valid() || b.BaselineRun == b.RunID || !b.BaselineReport.ID.Valid() || b.BaselineReport.Version != 1 {
			return false
		}
		switch b.Outcome {
		case QACorrectnessPass, QACorrectnessFindings:
			return b.Report != (InboxArtifactRef{})
		case QABaselineSucceeded, QABaselineFailed:
			return false
		}
	} else if b.BaselineReport != (InboxArtifactRef{}) {
		return false
	}
	switch b.Outcome {
	case "", QABaselineDeferred:
		return b.Report == (InboxArtifactRef{})
	case QABaselineFailed, QABaselineIncomplete, QABaselineSuperseded:
		return true
	case QABaselineSucceeded:
		return b.Report != (InboxArtifactRef{})
	}
	return false
}

func decodeQABaseline(namespace string, key string, raw []byte) (QABaseline, error) {
	var row QABaseline
	if json.Unmarshal(raw, &row, json.RejectUnknownMembers(true)) != nil || string(row.RunID) != key || !row.valid() || row.namespace() != namespace {
		return QABaseline{}, store.ErrCorrupt
	}
	return row, nil
}

func readQABaseline(db recordGetter, owner project.ID, run RunID) (QABaseline, error) {
	return readQAStage(db, owner, run, false)
}

func readQAStage(db recordGetter, owner project.ID, run RunID, correctness bool) (QABaseline, error) {
	namespace := qaBaselineNamespace
	if correctness {
		namespace = qaCorrectnessNamespace
	}
	return readQARow(db, owner, run, namespace)
}

func readRunQAStage(db recordGetter, run Run) (QABaseline, error) {
	if run.QASpecialized != "" {
		return readQARow(db, run.ProjectID, run.ID, run.QASpecialized.namespace())
	}
	return readQAStage(db, run.ProjectID, run.ID, run.QACorrectness)
}

func readQARow(db recordGetter, owner project.ID, run RunID, namespace string) (QABaseline, error) {
	row, _, err := read(db, namespace, string(run), decodeQABaseline)
	if err == nil && row.ProjectID != owner {
		return QABaseline{}, store.ErrCorrupt
	}
	return row, err
}

func (l *Local) ListQABaselines(page PageRequest) (Page[QABaseline], error) {
	return list(l.db, qaBaselineNamespace, page, func(key string) bool { return RunID(key).Valid() }, decodeQABaseline)
}

func (l *Local) ListQACorrectness(page PageRequest) (Page[QABaseline], error) {
	return list(l.db, qaCorrectnessNamespace, page, func(key string) bool { return RunID(key).Valid() }, decodeQABaseline)
}

func (l *Local) LatestQABaseline(owner project.ID, task TaskID) (QABaseline, error) {
	return readLatestQABaseline(l.db, owner, task)
}

func readLatestQABaseline(db recordGetter, owner project.ID, task TaskID) (QABaseline, error) {
	return readLatestQAStage(db, owner, task, false)
}

func readLatestQAStage(db recordGetter, owner project.ID, task TaskID, correctness bool) (QABaseline, error) {
	namespace := qaBaselineNamespace
	if correctness {
		namespace = qaCorrectnessNamespace
	}
	return readLatestQARow(db, owner, task, namespace)
}

func readLatestQARow(db recordGetter, owner project.ID, task TaskID, namespace string) (QABaseline, error) {
	raw, err := db.Get(namespace+".latest", buildIndexKey(owner, task))
	if err != nil || raw == nil {
		return QABaseline{}, err
	}
	row, err := readQARow(db, owner, RunID(raw), namespace)
	if err != nil || row.TaskID != task {
		return QABaseline{}, store.ErrCorrupt
	}
	return row, nil
}

func (b QABaseline) matches(task Task) bool {
	return b.Subject.revision() == task.PR && b.Plan == task.Plan && b.Split == task.Split && b.DecisionVersion == task.DecisionVersion &&
		b.PRHeadRevision == task.PRHeadRevision
}

func (b QABaseline) blocks(task Task) bool {
	return b.RunID != "" && (b.Outcome == "" || b.Outcome != QABaselineDeferred && b.matches(task))
}

func (l *Local) BindQABaseline(claim Reservation, spec QABaselineSpec) (Run, error) {
	return l.bindRun(claim.ProjectID, claim.ID, claim.Revision, nil, nil, &spec)
}

func bindQABaseline(db *eligibilityRecords, run Run, task Task, spec QABaselineSpec) ([]store.Change, store.NewEvent, error) {
	row := QABaseline{QABaselineSpec: spec, ProjectID: run.ProjectID, TaskID: run.TaskID, RunID: run.ID}
	if !row.valid() || task.Phase != PhaseQA || !eligibilityStatus(task, row.runningStage()) || !row.matches(task) {
		return nil, store.NewEvent{}, ErrConflict
	}
	if err := checkPRObservation(db, task, spec.Subject); err != nil {
		return nil, store.NewEvent{}, err
	}
	if row.Specialized.Kind != "" {
		if err := bindSpecializedQA(db, task, row); err != nil {
			return nil, store.NewEvent{}, err
		}
	} else if row.correctness() {
		if err := bindCorrectnessBaseline(db, task, spec); err != nil {
			return nil, store.NewEvent{}, err
		}
	} else {
		previous, err := readLatestQABaseline(db, task.ProjectID, task.ID)
		if err != nil || previous.blocks(task) {
			return nil, store.NewEvent{}, errors.Join(ErrConflict, err)
		}
		review, err := readLatestQAStage(db, task.ProjectID, task.ID, true)
		if err != nil || review.RunID != "" && review.Outcome == "" {
			return nil, store.NewEvent{}, errors.Join(ErrConflict, err)
		}
		pending, err := pendingSpecializedQA(db, task.ProjectID, task.ID)
		if err != nil || pending {
			return nil, store.NewEvent{}, errors.Join(ErrConflict, err)
		}
	}
	repository, _, err := read(db, projectRepositoryNamespace, string(run.ProjectID), decodeProjectRepository)
	if err != nil || repository != row.Repository {
		return nil, store.NewEvent{}, errors.Join(ErrConflict, err)
	}
	change, event, err := writeQABaseline(row)
	namespace := row.namespace()
	db.conditions = append(db.conditions, store.Condition{Namespace: namespace, Key: string(run.ID)})
	index := store.Change{Namespace: namespace + ".latest", Key: buildIndexKey(run.ProjectID, run.TaskID), Value: []byte(run.ID)}
	return []store.Change{change, index}, event, err
}

func writeQABaseline(row QABaseline) (store.Change, store.NewEvent, error) {
	if !row.valid() {
		return store.Change{}, store.NewEvent{}, ErrInvalid
	}
	raw, err := json.Marshal(row)
	namespace := row.namespace()
	return store.Change{Namespace: namespace, Key: string(row.RunID), Value: raw},
		store.NewEvent{Namespace: namespace, Data: raw}, err
}

func (a *Artifacts) WriteQABaselineEvidence(run Run, body []byte) (ArtifactVersion, error) {
	return a.writeBuildArtifact(run, ArtifactID(run.ClaimID), qaEvidenceTitle(run), buildEvidenceProvenance(run), body)
}

func qaEvidenceTitle(run Run) string {
	if run.QASpecialized != "" {
		return "Specialized QA evidence: " + string(run.QASpecialized)
	}
	if run.QACorrectness {
		return qaCorrectnessTitle
	}
	return qaBaselineTitle
}

func (a *Artifacts) OpenQABaselineEvidence(ctx context.Context, run Run) (io.ReadCloser, error) {
	id := ArtifactID(run.ClaimID)
	artifact, err := a.GetArtifactVersion(run.ProjectID, run.TaskID, id, 1)
	if err != nil {
		return nil, err
	}
	if artifact.Title != qaEvidenceTitle(run) || artifact.Provenance != buildEvidenceProvenance(run) {
		return nil, store.ErrCorrupt
	}
	return a.OpenArtifactContentContext(ctx, run.ProjectID, run.TaskID, id, 1)
}

type QABaselineResult struct {
	Outcome        QABaselineOutcome
	Report         InboxArtifactRef
	Message        string
	RequiredFacets QAFacets
}

func (l *Local) FinishQABaseline(owner project.ID, id RunID, result QABaselineResult) error {
	var err error
	for range 32 {
		err = l.finishQABaseline(owner, id, result)
		if !errors.Is(err, store.ErrConflict) {
			break
		}
	}
	return err
}

func (l *Local) finishQABaseline(owner project.ID, id RunID, result QABaselineResult) error {
	var observed eligibilityRecords
	var changes []store.Change
	var events []store.NewEvent
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		run, binding, err := readRun(&observed, owner, id)
		if err != nil {
			return err
		}
		row, err := readRunQAStage(&observed, run)
		if err != nil || row.Outcome != "" {
			return err
		}
		actor := qaBaselineActor
		if run.QASpecialized != "" {
			actor = "Shipit specialized QA"
		} else if run.QACorrectness {
			actor = qaCorrectnessActor
		}
		requiresSuccess := result.Outcome == QABaselineSucceeded || result.Outcome == QACorrectnessPass || result.Outcome == QACorrectnessFindings
		var evidence []InboxArtifactRef
		if result.Report != (InboxArtifactRef{}) {
			if result.Report != (InboxArtifactRef{ID: ArtifactID(run.ClaimID), Version: 1}) {
				return ErrConflict
			}
			if run.qaRunningStage() {
				if err := checkQAArtifact(&observed, run, result.Report); err != nil {
					return err
				}
			}
			evidence = append(evidence, result.Report)
		}
		if run.State == RunLaunchIntended {
			execution, err := readHarnessExecution(&observed, run, binding.claim)
			if err != nil {
				return err
			}
			if execution.Completion != nil {
				for _, output := range []HarnessOutput{execution.Completion.Stdout, execution.Completion.Stderr} {
					if output.Artifact != nil {
						evidence = append(evidence, InboxArtifactRef{ID: output.Artifact.ID, Version: output.Artifact.Version})
					}
				}
			}
			if !execution.CapacityReleased {
				return l.managedRunInbox(&observed, &changes, &events, run, actor, InboxInterruptedRun, evidence,
					"Shipit cannot verify that this QA process stopped. Its capacity and workspace remain held.",
					"Inspect the recorded QA run and its process.")
			}
			if result.Outcome == QABaselineDeferred || requiresSuccess && execution.Completion.Outcome != HarnessSucceeded {
				return ErrConflict
			}
		} else if requiresSuccess || result.Report != (InboxArtifactRef{}) {
			return ErrConflict
		}
		if err := checkInvestigationEvidenceRefs(&observed, run, evidence); err != nil {
			return err
		}
		if result.Outcome == "" {
			return ErrInvalid
		}
		row.Outcome, row.Report, row.RequiredFacets = result.Outcome, result.Report, result.RequiredFacets
		if !row.valid() {
			return ErrInvalid
		}
		task := binding.task
		owns := !task.FlowCard && task.Phase == PhaseQA && row.matches(task) && !task.Stopped &&
			(task.Status == StatusRunning && run.State == RunLaunchIntended || run.State == RunPrepared && eligibilityStatus(task, run.qaRunningStage()))
		if owns && run.qaRunningStage() {
			current, _, err := readEligibilitySubjects(&observed, task, binding.claim)
			if err == nil && current && requiresSuccess {
				err = checkRunningQADependencies(&observed, task, row)
			}
			if err != nil {
				return err
			}
			owns = current
		}
		if !owns {
			row.Outcome, row.RequiredFacets = QABaselineSuperseded, 0
			result.Message = "The recorded QA subject or task changed. Inspect this attempt's retained evidence."
		}
		if row.Outcome != QABaselineSucceeded && row.Outcome != QACorrectnessPass && row.Outcome != QABaselineDeferred {
			if owns {
				steps := []WorkflowStep{failQABaseline}
				if run.QASpecialized != "" {
					steps = []WorkflowStep{failQASpecialized}
				} else if run.QACorrectness {
					steps = []WorkflowStep{failQACorrectness}
				} else if run.State == RunPrepared {
					steps = []WorkflowStep{StartQA, failQABaseline}
				}
				change, audit, err := l.buildTaskWrite(task, steps, task.PR)
				if err != nil {
					return err
				}
				changes, events = append(changes, change), append(events, audit...)
			}
			kind := InboxIntegrationFailure
			if row.Outcome == QACorrectnessFindings {
				kind = InboxFindings
			}
			if err := l.managedRunInbox(&observed, &changes, &events, run, actor, kind, evidence, result.Message,
				"Review the exact QA run and evidence before deciding whether to retry QA."); err != nil {
				return err
			}
		}
		if err := l.releasePreparedManagedRun(run, binding, actor, &changes, &events); err != nil {
			return err
		}
		change, event, err := writeQABaseline(row)
		if err == nil {
			changes, events = append(changes, change), append(events, event)
		}
		return err
	})
	if err != nil || len(changes) == 0 {
		return err
	}
	return l.db.WriteIf(observed.conditions, changes, events)
}

func checkQAArtifact(db recordGetter, run Run, ref InboxArtifactRef) error {
	artifact, _, err := readArtifactVersion(db, run.ProjectID, run.TaskID, ref.ID, ref.Version)
	if err != nil || artifact.Title != qaEvidenceTitle(run) || artifact.Provenance != buildEvidenceProvenance(run) {
		return errors.Join(ErrConflict, err)
	}
	return nil
}
