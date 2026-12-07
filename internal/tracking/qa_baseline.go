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
	qaBaselineNamespace = "execution.qa_baselines"
	qaBaselineIndex     = "execution.qa_baselines.latest"
	qaBaselineActor     = "Shipit QA baseline"
	qaBaselineTitle     = "Repository QA baseline evidence"
)

type QABaselineOutcome string

const (
	QABaselineSucceeded  QABaselineOutcome = "succeeded"
	QABaselineFailed     QABaselineOutcome = "failed"
	QABaselineIncomplete QABaselineOutcome = "incomplete"
	QABaselineSuperseded QABaselineOutcome = "superseded"
	QABaselineDeferred   QABaselineOutcome = "deferred"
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
}

func (s QABaselineSpec) adapter() string {
	return (BuildSpec{Route: s.Route}).adapter()
}

type QABaseline struct {
	QABaselineSpec
	ProjectID project.ID
	TaskID    TaskID
	RunID     RunID
	Outcome   QABaselineOutcome
	Report    InboxArtifactRef
}

func (b QABaseline) valid() bool {
	if !b.ProjectID.Valid() || !b.TaskID.Valid() || !b.RunID.Valid() || !b.Repository.Valid() ||
		b.Repository.ProjectID != b.ProjectID || !b.Subject.valid() || !b.Plan.Valid() ||
		b.Split != (SplitOrigin{}) && !b.Split.Valid() ||
		b.Route.Harness != config.Codex && b.Route.Harness != config.ClaudeCode ||
		b.Report != (InboxArtifactRef{}) && (!b.Report.ID.Valid() || b.Report.Version != 1) {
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

func decodeQABaseline(_ string, key string, raw []byte) (QABaseline, error) {
	var row QABaseline
	if json.Unmarshal(raw, &row, json.RejectUnknownMembers(true)) != nil || string(row.RunID) != key || !row.valid() {
		return QABaseline{}, store.ErrCorrupt
	}
	return row, nil
}

func readQABaseline(db recordGetter, owner project.ID, run RunID) (QABaseline, error) {
	row, _, err := read(db, qaBaselineNamespace, string(run), decodeQABaseline)
	if err == nil && row.ProjectID != owner {
		return QABaseline{}, store.ErrCorrupt
	}
	return row, err
}

func (l *Local) ListQABaselines(page PageRequest) (Page[QABaseline], error) {
	return list(l.db, qaBaselineNamespace, page, func(key string) bool { return RunID(key).Valid() }, decodeQABaseline)
}

func readLatestQABaseline(db recordGetter, owner project.ID, task TaskID) (QABaseline, error) {
	raw, err := db.Get(qaBaselineIndex, buildIndexKey(owner, task))
	if err != nil || raw == nil {
		return QABaseline{}, err
	}
	row, err := readQABaseline(db, owner, RunID(raw))
	if err != nil || row.TaskID != task {
		return QABaseline{}, store.ErrCorrupt
	}
	return row, nil
}

func (b QABaseline) matches(task Task) bool {
	return b.Subject.revision() == task.PR && b.Plan == task.Plan && b.DecisionVersion == task.DecisionVersion
}

func (b QABaseline) blocks(task Task) bool {
	return b.RunID != "" && (b.Outcome == "" || b.Outcome != QABaselineDeferred && b.matches(task))
}

func (l *Local) BindQABaseline(claim Reservation, spec QABaselineSpec) (Run, error) {
	return l.bindRun(claim.ProjectID, claim.ID, claim.Revision, nil, nil, &spec)
}

func bindQABaseline(db *eligibilityRecords, run Run, task Task, spec QABaselineSpec) ([]store.Change, store.NewEvent, error) {
	row := QABaseline{QABaselineSpec: spec, ProjectID: run.ProjectID, TaskID: run.TaskID, RunID: run.ID}
	if !row.valid() || task.Phase != PhaseQA || !row.matches(task) || row.Split != task.Split {
		return nil, store.NewEvent{}, ErrConflict
	}
	previous, err := readLatestQABaseline(db, task.ProjectID, task.ID)
	if err != nil || previous.blocks(task) {
		return nil, store.NewEvent{}, errors.Join(ErrConflict, err)
	}
	repository, _, err := read(db, projectRepositoryNamespace, string(run.ProjectID), decodeProjectRepository)
	if err != nil || repository != row.Repository {
		return nil, store.NewEvent{}, errors.Join(ErrConflict, err)
	}
	change, event, err := writeQABaseline(row)
	db.conditions = append(db.conditions, store.Condition{Namespace: qaBaselineNamespace, Key: string(run.ID)})
	index := store.Change{Namespace: qaBaselineIndex, Key: buildIndexKey(run.ProjectID, run.TaskID), Value: []byte(run.ID)}
	return []store.Change{change, index}, event, err
}

func writeQABaseline(row QABaseline) (store.Change, store.NewEvent, error) {
	if !row.valid() {
		return store.Change{}, store.NewEvent{}, ErrInvalid
	}
	raw, err := json.Marshal(row)
	return store.Change{Namespace: qaBaselineNamespace, Key: string(row.RunID), Value: raw},
		store.NewEvent{Namespace: qaBaselineNamespace, Data: raw}, err
}

func (a *Artifacts) WriteQABaselineEvidence(run Run, body []byte) (ArtifactVersion, error) {
	return a.writeBuildArtifact(run, ArtifactID(run.ClaimID), qaBaselineTitle, buildEvidenceProvenance(run), body)
}

func (a *Artifacts) OpenQABaselineEvidence(ctx context.Context, run Run) (io.ReadCloser, error) {
	id := ArtifactID(run.ClaimID)
	artifact, err := a.GetArtifactVersion(run.ProjectID, run.TaskID, id, 1)
	if err != nil {
		return nil, err
	}
	if artifact.Title != qaBaselineTitle || artifact.Provenance != buildEvidenceProvenance(run) {
		return nil, store.ErrCorrupt
	}
	return a.OpenArtifactContentContext(ctx, run.ProjectID, run.TaskID, id, 1)
}

type QABaselineResult struct {
	Outcome QABaselineOutcome
	Report  InboxArtifactRef
	Message string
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
		row, err := readQABaseline(&observed, owner, id)
		if err != nil || row.Outcome != "" {
			return err
		}
		var evidence []InboxArtifactRef
		if result.Report != (InboxArtifactRef{}) {
			if result.Report != (InboxArtifactRef{ID: ArtifactID(run.ClaimID), Version: 1}) {
				return ErrConflict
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
				return l.managedRunInbox(&observed, &changes, &events, run, qaBaselineActor, InboxInterruptedRun, evidence,
					"Shipit cannot verify that this QA baseline process stopped. Its capacity and workspace remain held.",
					"Inspect the recorded QA run and its process.")
			}
			if result.Outcome == QABaselineDeferred || result.Outcome == QABaselineSucceeded && execution.Completion.Outcome != HarnessSucceeded {
				return ErrConflict
			}
		} else if result.Outcome == QABaselineSucceeded || result.Report != (InboxArtifactRef{}) {
			return ErrConflict
		}
		if err := checkInvestigationEvidenceRefs(&observed, run, evidence); err != nil {
			return err
		}
		if result.Outcome == "" {
			return ErrInvalid
		}
		row.Outcome, row.Report = result.Outcome, result.Report
		task := binding.task
		owns := task.Phase == PhaseQA && row.matches(task) && !task.Stopped &&
			(task.Status == StatusRunning && run.State == RunLaunchIntended || task.Status == StatusQueued && run.State == RunPrepared)
		if !owns {
			row.Outcome = QABaselineSuperseded
			result.Message = "The recorded QA subject or task changed. Inspect this attempt's retained evidence."
		}
		if row.Outcome != QABaselineSucceeded && row.Outcome != QABaselineDeferred {
			if owns {
				steps := []WorkflowStep{failQABaseline}
				if run.State == RunPrepared {
					steps = []WorkflowStep{StartQA, failQABaseline}
				}
				change, audit, err := l.buildTaskWrite(task, steps, task.PR)
				if err != nil {
					return err
				}
				changes, events = append(changes, change), append(events, audit...)
			}
			if err := l.managedRunInbox(&observed, &changes, &events, run, qaBaselineActor, InboxIntegrationFailure, evidence, result.Message,
				"Review the exact QA baseline run and evidence before deciding whether to retry QA."); err != nil {
				return err
			}
		}
		if err := l.releasePreparedManagedRun(run, binding, qaBaselineActor, &changes, &events); err != nil {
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
