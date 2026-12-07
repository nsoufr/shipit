package tracking

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const investigationNamespace = "execution.investigations"
const investigationActor = "Shipit investigation"

type InvestigationSpec struct {
	Route     config.Route `json:"route"`
	CommonDir string       `json:"common_dir"`
	Commit    string       `json:"commit"`
}

type Investigation struct {
	ProjectID project.ID `json:"project_id"`
	RunID     RunID      `json:"run_id"`
	InvestigationSpec
	Outcome      InvestigationOutcome `json:"outcome,omitempty"`
	RetryVersion uint64               `json:"retry_version,omitempty"`
}

type InvestigationOutcome string

const (
	InvestigationHandoff     InvestigationOutcome = "handoff"
	InvestigationFailed      InvestigationOutcome = "failed"
	InvestigationInterrupted InvestigationOutcome = "interrupted"
	InvestigationDeferred    InvestigationOutcome = "deferred"
	InvestigationSuperseded  InvestigationOutcome = "superseded"
)

func investigationPhase(phase Phase) bool { return phase == PhaseBacklog || phase == PhaseShaping }

func (spec InvestigationSpec) valid(owner project.ID) bool {
	identity := project.Identity{ID: owner, CommonDir: spec.CommonDir}
	return identity.ValidReference() && ValidResourceCommit(spec.Commit) &&
		(spec.Route.Harness == config.Codex || spec.Route.Harness == config.ClaudeCode) &&
		strings.IndexByte(spec.Route.Model, 0) == -1
}

func (spec InvestigationSpec) adapter() string {
	if spec.Route.Harness == config.Codex {
		return "codex"
	}
	return "claude"
}

// BindInvestigation adds an immutable investigation subject to the ordinary
// prepared run in the same transaction. It does not authorize a process.
func (l *Local) BindInvestigation(claim Reservation, spec InvestigationSpec) (Run, error) {
	if !spec.valid(claim.ProjectID) {
		return Run{}, ErrInvalid
	}
	return l.bindRun(claim.ProjectID, claim.ID, claim.Revision, &spec)
}

func investigationBinding(run Run, spec InvestigationSpec) ([]store.Condition, store.Change, store.NewEvent) {
	row := Investigation{ProjectID: run.ProjectID, RunID: run.ID, InvestigationSpec: spec}
	key := string(run.ID)
	change, event := investigationWrite(row)
	return []store.Condition{{Namespace: investigationNamespace, Key: key}}, change, event
}

func investigationWrite(row Investigation) (store.Change, store.NewEvent) {
	// The row contains only JSON scalars whose types have no custom encoding.
	data, _ := json.Marshal(row)
	return store.Change{Namespace: investigationNamespace, Key: string(row.RunID), Value: data},
		store.NewEvent{Namespace: investigationNamespace, Data: data}
}

func decodeInvestigation(_ string, key string, value []byte) (Investigation, error) {
	var row Investigation
	if json.Unmarshal(value, &row, json.RejectUnknownMembers(true)) != nil ||
		!row.RunID.Valid() || string(row.RunID) != key || !row.InvestigationSpec.valid(row.ProjectID) ||
		row.RetryVersion != 0 && !row.recoverable() {
		return Investigation{}, store.ErrCorrupt
	}
	switch row.Outcome {
	case "", InvestigationHandoff, InvestigationFailed, InvestigationInterrupted, InvestigationDeferred, InvestigationSuperseded:
		return row, nil
	default:
		return Investigation{}, store.ErrCorrupt
	}
}

func (row Investigation) recoverable() bool {
	return row.Outcome == InvestigationFailed || row.Outcome == InvestigationSuperseded
}

func readInvestigation(db recordGetter, owner project.ID, id RunID) (Investigation, error) {
	row, _, err := read(db, investigationNamespace, string(id), decodeInvestigation)
	if err == nil && row.ProjectID != owner {
		return Investigation{}, store.ErrCorrupt
	}
	return row, err
}

func readInvestigationFailure(db recordGetter, task Task, id RunID) (Investigation, []byte, error) {
	row, raw, err := read(db, investigationNamespace, string(id), decodeInvestigation)
	if err != nil {
		return row, raw, err
	}
	run, _, err := read(db, runNamespace(task.ProjectID), string(id), decodeRun)
	if err != nil {
		return row, raw, err
	}
	if row.ProjectID != task.ProjectID || !row.recoverable() || !run.Investigation || run.TaskID != task.ID {
		return row, raw, ErrConflict
	}
	return row, raw, nil
}

func (l *Local) investigationRetryWrite(task Task, decision HumanDecision) (store.Condition, store.Change, error) {
	row, raw, err := readInvestigationFailure(l.db, task, decision.InvestigationFailure)
	if err != nil || row.RetryVersion != 0 {
		return store.Condition{}, store.Change{}, errors.Join(ErrConflict, err)
	}
	row.RetryVersion = decision.Version
	change, _ := investigationWrite(row)
	return store.Condition{Namespace: change.Namespace, Key: change.Key, Expected: raw}, change, nil
}

// ListInvestigations supports the daemon's restart reconciliation. Completed
// receipts stay available to the native selection and investigation history.
func (l *Local) ListInvestigations(page PageRequest) (Page[Investigation], error) {
	return list(l.db, investigationNamespace, page, func(key string) bool { return RunID(key).Valid() }, decodeInvestigation)
}

func (l *Local) investigationLaunch(row Investigation, run Run, task Task, launch *harnessLaunchSpec) ([]store.Change, []store.NewEvent, error) {
	if row.RunID == "" {
		return nil, nil, nil
	}
	if row.Outcome != "" || launch == nil || row.adapter() != launch.adapter {
		return nil, nil, ErrConflict
	}
	return l.investigationTaskWrite(task, StartShaping, run.ID)
}

func (l *Local) investigationTaskWrite(task Task, step WorkflowStep, run RunID) ([]store.Change, []store.NewEvent, error) {
	steps := []WorkflowStep{step}
	if task.Phase == PhaseBacklog {
		steps = []WorkflowStep{QueueShaping, step}
	}
	if task.Revision > math.MaxUint64-uint64(len(steps)) {
		return nil, nil, ErrConflict
	}
	var events []store.NewEvent
	for _, step := range steps {
		event := workflowAudit(task, "workflow."+string(step))
		task = workflowStepResult(task, step, workflowSteps[step].to, task.PR)
		if task.Status == StatusFailed {
			task.InvestigationFailure = run
		}
		task.Revision++
		task.UpdatedAt = l.updatedAt(task.UpdatedAt)
		event.Revision, event.At, event.Phase, event.Status, event.PR = task.Revision, task.UpdatedAt, task.Phase, task.Status, task.PR
		value, err := json.Marshal(event)
		if err != nil {
			return nil, nil, err
		}
		events = append(events, store.NewEvent{Namespace: auditNamespace, Data: value})
	}
	value, err := json.Marshal(task)
	return []store.Change{{Namespace: taskNamespace(task.ProjectID), Key: string(task.ID), Value: value}}, events, err
}

func investigationNoticeID(owner project.ID, reason string) InboxID {
	sum := sha256.Sum256([]byte("investigation prerequisite " + string(owner) + " " + reason))
	return InboxID(hex.EncodeToString(sum[:16]))
}

// NoticeInvestigationPrerequisite records at most one outstanding issue of a
// given kind per project. It has no task and changes no workflow.
func (l *Local) NoticeInvestigationPrerequisite(owner project.ID, reason, message, action string) error {
	id := investigationNoticeID(owner, reason)
	_, err := l.GetInboxEntry(owner, id)
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	_, err = l.createInboxEntry(owner, id, InboxDraft{
		Kind: InboxIntegrationFailure, Message: message, ActionHint: action,
		Provenance: Provenance{Source: SourceUnknown, Author: investigationActor, Reference: reason},
	})
	return err
}

func (a *Artifacts) WriteInvestigationEvidence(run Run, body []byte) (ArtifactVersion, error) {
	// This ID belongs to an exact attempt. If publication is interrupted
	// after recording the version, reuse that immutable version on restart.
	id := ArtifactID(run.ClaimID)
	current, err := a.GetArtifactVersion(run.ProjectID, run.TaskID, id, 1)
	if !errors.Is(err, ErrNotFound) {
		if err == nil {
			sum := sha256.Sum256(body)
			if current.SHA256 != hex.EncodeToString(sum[:]) || current.Provenance.Reference != string(run.ID) {
				return ArtifactVersion{}, store.ErrCorrupt
			}
		}
		return current, err
	}
	return a.createArtifact(run.ProjectID, run.TaskID, id, ArtifactDraft{
		Title:      "Preliminary investigation",
		Provenance: Provenance{Source: SourceHarness, Author: run.HarnessAdapter, Reference: string(run.ID)},
	}, bytes.NewReader(body))
}

type InvestigationResult struct {
	Outcome  InvestigationOutcome
	Message  string
	Action   string
	Evidence []InboxArtifactRef
}

type investigationPublication struct {
	run      Run
	binding  runClaimObservation
	row      Investigation
	recovery RecoveryReceipt
	result   InvestigationResult
}

// FinishInvestigation publishes the task and exact inbox receipt together.
// A completed runner stop receipt or a never-launched run is required for
// capacity release. Intent with uncertain process state stays fenced.
func (l *Local) FinishInvestigation(owner project.ID, id RunID, result InvestigationResult) error {
	for range 32 {
		err := l.finishInvestigation(owner, id, result)
		if !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
	return ErrConflict
}

func (l *Local) finishInvestigation(owner project.ID, id RunID, result InvestigationResult) error {
	var publication investigationPublication
	var observed eligibilityRecords
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		var err error
		publication, err = observeInvestigationPublication(&observed, owner, id, result)
		return err
	})
	if err != nil || publication.row.Outcome != "" {
		return err
	}
	return l.commitInvestigation(observed.conditions, publication)
}

func observeInvestigationPublication(db *eligibilityRecords, owner project.ID, id RunID, result InvestigationResult) (investigationPublication, error) {
	var p investigationPublication
	var err error
	p.run, p.binding, err = readRun(db, owner, id)
	if err != nil {
		return p, err
	}
	p.row, err = readInvestigation(db, owner, id)
	if err != nil || p.row.Outcome != "" {
		return p, err
	}
	run, claim, task := p.run, p.binding.claim, p.binding.task
	if run.State == RunPrepared {
		if result.Outcome != InvestigationFailed && result.Outcome != InvestigationDeferred {
			return p, ErrConflict
		}
	} else {
		execution, err := readHarnessExecution(db, run, claim)
		if err != nil {
			return p, err
		}
		switch {
		case !execution.CapacityReleased:
			if result.Outcome != InvestigationInterrupted {
				return p, ErrConflict
			}
			p.recovery, _, err = read(db, recoveryNamespace, string(claim.ID), decodeRecoveryReceipt)
			if err == nil {
				err = validateRecoveryReceipt(db, p.recovery, claim, run)
			}
			if err != nil && !errors.Is(err, ErrNotFound) {
				return p, err
			}
		case result.Outcome == InvestigationHandoff:
			if execution.Completion.Outcome != HarnessSucceeded || len(result.Evidence) == 0 ||
				result.Evidence[0] != (InboxArtifactRef{ID: ArtifactID(run.ClaimID), Version: 1}) {
				return p, ErrConflict
			}
			// This is the same underlying target the native API will select
			// after publication, irrespective of model-produced evidence.
			if _, _, err := nativeTarget(db, owner, task.ID, id); err != nil {
				return p, err
			}
		case result.Outcome != InvestigationFailed:
			return p, ErrConflict
		}
	}
	launchedRevision := run.TaskRevision + 1
	if run.Phase == PhaseBacklog {
		launchedRevision++ // QueueShaping was part of the launch commit.
	}
	current := task.DecisionVersion == run.DecisionVersion && task.PR == run.PR &&
		(run.State == RunPrepared && task.Revision == run.TaskRevision ||
			run.State == RunLaunchIntended && task.Revision == launchedRevision && task.Phase == PhaseShaping && task.Status == StatusRunning)
	if !current && result.Outcome != InvestigationDeferred && result.Outcome != InvestigationInterrupted {
		result.Outcome = InvestigationSuperseded
		result.Message = "The task changed during preliminary investigation. Its current workflow was preserved."
		result.Action = "Review this run's evidence alongside the current task."
		if task.Phase == PhaseShaping && task.Status == StatusRunning {
			result.Message = "The task was edited during preliminary investigation. Review the run against the current report before choosing whether to investigate again."
		}
	}
	p.result = result
	if result.Outcome == InvestigationDeferred || p.recovery.ClaimID != "" {
		return p, nil
	}
	_, _, err = read(db, inboxNamespace(owner), string(claim.ID), decodeInboxEntry)
	if !errors.Is(err, ErrNotFound) {
		return p, store.ErrCorrupt
	}
	for _, ref := range result.Evidence {
		head, _, err := readArtifactHead(db, owner, task.ID, ref.ID)
		if err != nil || ref.Version > head {
			return p, errors.Join(ErrConflict, err)
		}
		if _, _, err := readArtifactVersion(db, owner, task.ID, ref.ID, ref.Version); err != nil {
			return p, err
		}
	}
	return p, nil
}

func (l *Local) commitInvestigation(conditions []store.Condition, p investigationPublication) error {
	run, task, claim := p.run, p.binding.task, p.binding.claim
	p.row.Outcome = p.result.Outcome
	change, event := investigationWrite(p.row)
	changes, events := []store.Change{change}, []store.NewEvent{event}
	at, err := l.executionMutationTime()
	if err != nil {
		return err
	}
	if run.State == RunPrepared && claim.Revision == 1 {
		head := p.binding.head
		if head.Generation == math.MaxUint64 {
			return ErrConflict
		}
		head, claim = releaseReservation(head, claim, laterTime(at, head.UpdatedAt), investigationActor)
		released, audit, err := reservationWrite(head, claim, false)
		if err != nil {
			return err
		}
		changes, events = append(changes, released...), append(events, audit)
	}
	if step := investigationFinalStep(p); step != "" {
		writes, audit, err := l.investigationTaskWrite(task, step, run.ID)
		if err != nil {
			return err
		}
		changes, events = append(changes, writes...), append(events, audit...)
	}
	if p.result.Outcome != InvestigationDeferred && p.recovery.ClaimID == "" {
		writes, audit, err := investigationInbox(p, at)
		if err != nil {
			return err
		}
		changes, events = append(changes, writes...), append(events, audit...)
	}
	return l.db.WriteIf(conditions, changes, events)
}

func investigationFinalStep(p investigationPublication) WorkflowStep {
	task := p.binding.task
	switch {
	case p.result.Outcome == InvestigationHandoff:
		return AwaitShapingDecision
	case p.result.Outcome == InvestigationFailed && task.Status == StatusQueued:
		return failQueuedInvestigation
	case (p.result.Outcome == InvestigationFailed || p.result.Outcome == InvestigationInterrupted || p.result.Outcome == InvestigationSuperseded) &&
		task.Phase == PhaseShaping && task.Status == StatusRunning:
		return failRunningInvestigation
	default:
		return ""
	}
}

func investigationInbox(p investigationPublication, at time.Time) ([]store.Change, []store.NewEvent, error) {
	run, task, result := p.run, p.binding.task, p.result
	entry := InboxEntry{
		ID: InboxID(run.ClaimID), ProjectID: run.ProjectID, Revision: 1, CreatedAt: at, UpdatedAt: at,
		InboxDraft: InboxDraft{
			Kind: InboxDecision, TaskID: run.TaskID, Message: result.Message,
			ActionHint: result.Action, Artifacts: result.Evidence,
			Provenance: Provenance{Source: SourceUnknown, Author: investigationActor, Reference: string(run.ID)},
		},
	}
	var changes []store.Change
	var events []store.NewEvent
	switch result.Outcome {
	case InvestigationHandoff:
		entry.Kind = InboxShapingHandoff
		entry.ActionHint = fmt.Sprintf("Run shipit session open --project-id %s --run-id %s %s to continue shaping in the original session.", run.ProjectID, run.ID, task.ID)
	case InvestigationInterrupted:
		entry.Kind = InboxInterruptedRun
		entry.Artifacts = nil // Keep this compatible with the startup recovery receipt.
		receipt := RecoveryReceipt{
			ProjectID: run.ProjectID, TaskID: run.TaskID, TaskRevision: run.TaskRevision, ClaimID: run.ClaimID,
			RunID: run.ID, InboxID: entry.ID, Disposition: RecoveryUncertain, ObservedAt: at,
		}
		data, err := json.Marshal(receipt)
		if err != nil {
			return nil, nil, err
		}
		changes = append(changes, store.Change{Namespace: recoveryNamespace, Key: string(run.ClaimID), Value: data})
		events = append(events, store.NewEvent{Namespace: recoveryNamespace, Data: data})
	}
	if !entry.InboxDraft.Valid() {
		return nil, nil, ErrInvalid
	}
	change, event, err := inboxWrite(entry, "inbox.created")
	return append(changes, change), append(events, event), err
}
