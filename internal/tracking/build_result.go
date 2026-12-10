package tracking

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
)

type BuildResult struct {
	BranchObserved bool
	BranchHead     string
	Outcome        BuildOutcome
	Publication    publication.Result
	Pull           BuildPull
	Evidence       []InboxArtifactRef
	Message        string
}

const buildEvidenceTitle = "Build implementation evidence"

func buildEvidenceProvenance(run Run) Provenance {
	return Provenance{Source: SourceHarness, Author: run.HarnessAdapter, Reference: string(run.ID)}
}

// WriteBuildEvidence records the same immutable report on replay.
func (a *Artifacts) WriteBuildEvidence(run Run, body []byte) (ArtifactVersion, error) {
	return a.writeBuildArtifact(run, ArtifactID(run.ClaimID), buildEvidenceTitle, buildEvidenceProvenance(run), body)
}

// BuildEvidenceRef recovers the verified immutable version reserved by the run.
// Ordinary artifact creation allocates its own ID and appends cannot replace v1.
func (a *Artifacts) BuildEvidenceRef(ctx context.Context, run Run) (InboxArtifactRef, error) {
	ref := InboxArtifactRef{ID: ArtifactID(run.ClaimID), Version: 1}
	artifact, err := a.GetArtifactVersion(run.ProjectID, run.TaskID, ref.ID, ref.Version)
	if err != nil {
		return InboxArtifactRef{}, err
	}
	if artifact.Title != buildEvidenceTitle || artifact.Provenance != buildEvidenceProvenance(run) {
		return InboxArtifactRef{}, store.ErrCorrupt
	}
	content, err := a.OpenArtifactContentContext(ctx, run.ProjectID, run.TaskID, ref.ID, ref.Version)
	if err != nil {
		return InboxArtifactRef{}, err
	}
	return ref, content.Close()
}

func (a *Artifacts) WriteBuildReceipt(run Run, body []byte) (ArtifactVersion, error) {
	provenance := Provenance{Source: SourceUnknown, Author: buildActor, Reference: string(run.ID)}
	id := ArtifactID(strings.TrimPrefix(string(run.ID), "run_"))
	return a.writeBuildArtifact(run, id, "Build publication receipt", provenance, body)
}

func (a *Artifacts) writeBuildArtifact(run Run, id ArtifactID, title string, provenance Provenance, body []byte) (ArtifactVersion, error) {
	current, err := a.GetArtifactVersion(run.ProjectID, run.TaskID, id, 1)
	if errors.Is(err, ErrNotFound) {
		return a.createArtifact(run.ProjectID, run.TaskID, id, ArtifactDraft{
			Title: title, Provenance: provenance,
		}, bytes.NewReader(body))
	}
	if err != nil {
		return ArtifactVersion{}, err
	}
	sum := sha256.Sum256(body)
	if current.SHA256 != hex.EncodeToString(sum[:]) || current.Provenance != provenance {
		return ArtifactVersion{}, store.ErrCorrupt
	}
	content, err := a.OpenArtifactContent(run.ProjectID, run.TaskID, id, 1)
	if err != nil {
		return ArtifactVersion{}, err
	}
	return current, content.Close()
}

func ownsBuildTask(run Run, task Task) bool {
	return task.Phase == PhaseBuild && task.Plan == run.Plan && task.PR == run.PR &&
		task.BuildDecisionVersion == run.BuildDecisionVersion && task.DecisionVersion == run.DecisionVersion &&
		(task.Status == StatusRunning && run.State == RunLaunchIntended || task.Status == StatusQueued && run.State == RunPrepared)
}

func buildAuthority(db recordGetter, run Run, task Task, row Build) (bool, error) {
	if !ownsBuildTask(run, task) {
		return false, nil
	}
	planCurrent, handoff, err := readEligibilitySubjects(db, task, Reservation{})
	if err != nil || !planCurrent || handoff == nil {
		return false, err
	}
	graph, _, err := readTaskGraph(db, run.ProjectID)
	return err == nil && handoff.GraphRevision == row.GraphRevision && handoff.matchesGraph(task, graph), err
}

func (l *Local) FenceBuildPush(owner project.ID, id RunID, candidate BuildCandidate) error {
	return l.advanceBuild(owner, id, l.db.WriteIf, func(row Build, run Run, db recordGetter) (Build, error) {
		if row.Candidate != (BuildCandidate{}) || candidate.Report.ID != ArtifactID(run.ClaimID) ||
			candidate.Head == row.Source || candidate.Head == row.Prior.Head {
			return Build{}, ErrConflict
		}
		if err := checkInvestigationEvidenceRefs(db, run, []InboxArtifactRef{candidate.Report}); err != nil {
			return Build{}, err
		}
		row.Candidate = candidate
		return row, nil
	})
}

func (l *Local) FenceBuildDraft(owner project.ID, id RunID) error {
	return l.CommitBuildDraftDispatch(owner, id, nil, nil, nil)
}

// CommitBuildDraftDispatch authorizes the Build and publication journal in the
// same transaction. Stop and other authority changes compete with that commit.
func (l *Local) CommitBuildDraftDispatch(owner project.ID, id RunID, conditions []store.Condition,
	changes []store.Change, events []store.NewEvent) error {
	commit := func(buildConditions []store.Condition, buildChanges []store.Change, buildEvents []store.NewEvent) error {
		return l.db.WriteIf(append(buildConditions, conditions...), append(buildChanges, changes...), append(buildEvents, events...))
	}
	return l.advanceBuild(owner, id, commit, func(row Build, _ Run, _ recordGetter) (Build, error) {
		if row.DraftFenced || row.Candidate == (BuildCandidate{}) || row.Prior != (BuildPull{}) {
			return Build{}, ErrConflict
		}
		row.DraftFenced = true
		return row, nil
	})
}

func (l *Local) advanceBuild(owner project.ID, id RunID, commit publication.DispatchCommit, update func(Build, Run, recordGetter) (Build, error)) error {
	var observed eligibilityRecords
	var row Build
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		run, binding, rowBefore, execution, err := observeBuild(&observed, owner, id)
		if err != nil {
			return err
		}
		if rowBefore.Outcome != "" || binding.control.State != ExecutionEnabled ||
			!execution.CapacityReleased || execution.Completion.Outcome != HarnessSucceeded {
			return ErrConflict
		}
		authorized, err := buildAuthority(&observed, run, binding.task, rowBefore)
		if err != nil || !authorized {
			return errors.Join(ErrConflict, err)
		}
		row, err = update(rowBefore, run, &observed)
		return err
	})
	if err != nil {
		return err
	}
	change, event, err := buildWrite(row)
	if err != nil {
		return err
	}
	return commit(observed.conditions, []store.Change{change}, []store.NewEvent{event})
}

func observeBuild(db recordGetter, owner project.ID, id RunID) (Run, runClaimObservation, Build, HarnessExecution, error) {
	run, binding, err := readRun(db, owner, id)
	if err != nil {
		return Run{}, binding, Build{}, HarnessExecution{}, err
	}
	row, err := readBuild(db, owner, id)
	if err != nil || run.State == RunPrepared {
		return run, binding, row, HarnessExecution{}, err
	}
	execution, err := readHarnessExecution(db, run, binding.claim)
	return run, binding, row, execution, err
}

func (l *Local) FinishBuild(owner project.ID, id RunID, result BuildResult) error {
	var err error
	for range 32 {
		err = l.finishBuild(owner, id, result)
		if !errors.Is(err, store.ErrConflict) {
			break
		}
	}
	return err
}

func (l *Local) finishBuild(owner project.ID, id RunID, result BuildResult) error {
	var observed eligibilityRecords
	var changes []store.Change
	var events []store.NewEvent
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		run, binding, row, execution, err := observeBuild(&observed, owner, id)
		if err != nil || row.Outcome != "" {
			return err
		}
		if err := checkInvestigationEvidenceRefs(&observed, run, result.Evidence); err != nil {
			return err
		}
		if run.State == RunLaunchIntended && !execution.CapacityReleased {
			return l.managedRunInbox(&observed, &changes, &events, run, buildActor, InboxInterruptedRun, result.Evidence,
				"Shipit cannot verify that this Build process stopped. Its capacity and workspace remain held.",
				"Inspect the exact run and its process. A held claim prevents another launch.")
		}
		if result.Outcome != BuildReady && result.Outcome != BuildFailed && result.Outcome != BuildDeferred {
			return ErrInvalid
		}
		row.Publication, row.CurrentPull = result.Publication, result.Pull
		row.BranchObserved, row.BranchHead = result.BranchObserved, result.BranchHead
		if result.Outcome == BuildReady && (!execution.CapacityReleased || execution.Completion.Outcome != HarnessSucceeded ||
			row.CurrentPull == (BuildPull{}) || !eligibleBuildPublication(row)) {
			return ErrConflict
		}
		row.Outcome = result.Outcome
		if row.Outcome == BuildReady && row.Prior == (BuildPull{}) {
			row.PublicationRecordedAt = l.now().UTC()
		}
		task := binding.task
		if result.Outcome != BuildDeferred {
			if err := l.buildWorkflowResult(&observed, &changes, &events, run, task, &row, result); err != nil {
				return err
			}
		}
		if err := l.releasePreparedManagedRun(run, binding, buildActor, &changes, &events); err != nil {
			return err
		}
		change, event, err := buildWrite(row)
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

func eligibleBuildPublication(row Build) bool {
	pull := row.CurrentPull
	if row.Prior != (BuildPull{}) {
		return pull.Number == row.Prior.Number && pull.ID == row.Prior.ID
	}
	receipt := row.Publication.Receipt
	return (row.Publication.Status == publication.Confirmed || row.Publication.Status == publication.Observed) &&
		receipt.Pull.Repository == row.SCM.Repository && receipt.Pull.Number == pull.Number &&
		receipt.PullID == pull.ID && receipt.ObjectID == pull.ID && receipt.AuthorID == row.SCM.AuthorID &&
		receipt.Head.SHA == pull.Head && receipt.Head.Branch == pull.Branch && receipt.Head.Repository == row.SCM.Repository &&
		receipt.Base.SHA == row.BaseSHA && receipt.Base.Branch == row.SCM.BaseBranch && receipt.Base.Repository == row.SCM.Repository
}

func (l *Local) buildWorkflowResult(db *eligibilityRecords, changes *[]store.Change, events *[]store.NewEvent,
	run Run, task Task, row *Build, result BuildResult) error {
	current, err := buildAuthority(db, run, task, *row)
	if err != nil {
		return err
	}
	step := ReportBuildFailure
	linked := task.PR
	if !current {
		row.Outcome = BuildSuperseded
		result.Message = "The Build release, plan, or task changed. Review the retained run and any remote evidence."
	} else if row.Outcome == BuildReady {
		step, linked = ReportBuildReady, row.CurrentPull.Revision(row.SCM.Repository)
	}
	if ownsBuildTask(run, task) {
		steps := []WorkflowStep{step}
		if run.State == RunPrepared {
			steps = []WorkflowStep{StartBuild, step}
		}
		change, audit, err := l.buildTaskWrite(task, steps, linked)
		if err != nil {
			return err
		}
		*changes, *events = append(*changes, change), append(*events, audit...)
	}
	if row.Outcome == BuildReady {
		return nil
	}
	if row.Publication.Receipt.Pull.Number > 0 {
		result.Message += fmt.Sprintf(" The publication journal retained GitHub PR #%d under %s/%s.",
			row.Publication.Receipt.Pull.Number, row.SCM.Repository.Owner, row.SCM.Repository.Name)
	}
	return l.managedRunInbox(db, changes, events, run, buildActor, InboxIntegrationFailure, result.Evidence, result.Message,
		"Review the exact Build run and evidence. Use an explicit Repair decision after resolving the cause, or return the task to shaping.")
}

func (l *Local) managedRunInbox(db recordGetter, changes *[]store.Change, events *[]store.NewEvent,
	run Run, actor string, kind InboxKind, evidence []InboxArtifactRef, message, action string) error {
	id := InboxID(run.ClaimID)
	_, _, err := read(db, inboxNamespace(run.ProjectID), string(id), decodeInboxEntry)
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	at, err := l.executionMutationTime()
	if err != nil {
		return err
	}
	entry := InboxEntry{
		ID: id, ProjectID: run.ProjectID, Revision: 1, CreatedAt: at, UpdatedAt: at,
		InboxDraft: InboxDraft{Kind: kind, TaskID: run.TaskID, Message: message, ActionHint: action, Artifacts: evidence,
			Provenance: Provenance{Source: SourceUnknown, Author: actor, Reference: string(run.ID)}},
	}
	change, event, err := inboxWrite(entry, "inbox.created")
	*changes, *events = append(*changes, change), append(*events, event)
	return err
}

func (l *Local) releasePreparedManagedRun(run Run, binding runClaimObservation, actor string,
	changes *[]store.Change, events *[]store.NewEvent) error {
	if run.State != RunPrepared || binding.claim.Revision != 1 {
		return nil
	}
	head := binding.head
	at, err := l.executionMutationTime()
	if err != nil || head.Generation == math.MaxUint64 {
		return errors.Join(ErrConflict, err)
	}
	head, claim := releaseReservation(head, binding.claim, laterTime(at, head.UpdatedAt), actor)
	released, event, err := reservationWrite(head, claim, false)
	if err != nil {
		return err
	}
	*changes, *events = append(*changes, released...), append(*events, event)
	return nil
}
