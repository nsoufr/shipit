package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const runAuditNamespace = "execution.runs"

func runNamespace(owner project.ID) string { return runAuditNamespace + "." + string(owner) }

func runBindingNamespace(owner project.ID) string {
	return runAuditNamespace + ".claims." + string(owner)
}

// A claim's canonical primary key protects its binding even if the lookup
// index is missing. Claim identities are globally unique.
func runIDForClaim(claim ClaimID) RunID {
	digest := sha256.Sum256([]byte("shipit.execution.run.v1\x00" + string(claim)))
	return RunID("run_" + hex.EncodeToString(digest[:16]))
}

type runRecord struct {
	Kind RunState `json:"kind"`
	Run
}

func decodeRun(namespace, key string, data []byte) (Run, error) {
	var row struct {
		runRecord
		Plan                 *PlanVersion   `json:"plan"`
		PR                   *PRRevision    `json:"pr"`
		DecisionVersion      *uint64        `json:"decision_version"`
		BuildDecisionVersion *uint64        `json:"build_decision_version"`
		CreatedAt            jsontext.Value `json:"created_at"`
		LaunchIntentAt       jsontext.Value `json:"launch_intent_at"`
	}
	if json.Unmarshal(data, &row, json.RejectUnknownMembers(true)) != nil || row.Plan == nil || row.PR == nil ||
		row.DecisionVersion == nil || row.BuildDecisionVersion == nil {
		return Run{}, store.ErrCorrupt
	}
	run := row.Run
	run.Plan, run.PR = *row.Plan, *row.PR
	run.DecisionVersion, run.BuildDecisionVersion = *row.DecisionVersion, *row.BuildDecisionVersion
	if !run.ProjectID.Valid() || !run.ClaimID.Valid() || !validRunSubject(run.TaskID, run.TaskRevision, run.Skill != "") ||
		run.ID != runIDForClaim(run.ClaimID) || string(run.ID) != key || runNamespace(run.ProjectID) != namespace ||
		row.Kind != run.State || !decodeExecutionTime(row.CreatedAt, &run.CreatedAt) {
		return Run{}, store.ErrCorrupt
	}
	switch {
	case run.State == RunPrepared && run.Revision == 1 && row.LaunchIntentAt == nil && run.HarnessAdapter == "":
		return run, nil
	case run.State == RunLaunchIntended && run.Revision == 2 &&
		decodeExecutionTime(row.LaunchIntentAt, &run.LaunchIntentAt) && !run.LaunchIntentAt.Before(run.CreatedAt) &&
		(run.HarnessAdapter == "" || harness.ValidAdapter(run.HarnessAdapter)):
		return run, nil
	default:
		return Run{}, store.ErrCorrupt
	}
}

func decodeRunBinding(_, _ string, data []byte) (RunID, error) {
	id := RunID(data)
	if !id.Valid() {
		return "", store.ErrCorrupt
	}
	return id, nil
}

func readBoundRun(db recordGetter, owner project.ID, claim ClaimID) (Run, runClaimObservation, error) {
	id, _, err := read(db, runBindingNamespace(owner), string(claim), decodeRunBinding)
	if err != nil {
		return Run{}, runClaimObservation{}, err
	}
	run, binding, err := readRun(db, owner, id)
	if errors.Is(err, ErrNotFound) || err == nil && run.ClaimID != claim {
		return Run{}, runClaimObservation{}, store.ErrCorrupt
	}
	return run, binding, err
}

// A missing lookup proves absence only if the canonical primary is absent too.
func readRunForBinding(db recordGetter, owner project.ID, claim ClaimID) (Run, runClaimObservation, error) {
	run, binding, err := readBoundRun(db, owner, claim)
	if !errors.Is(err, ErrNotFound) {
		return run, binding, err
	}
	primary, err := db.Get(runNamespace(owner), string(runIDForClaim(claim)))
	if err != nil || primary != nil {
		return Run{}, runClaimObservation{}, store.ErrCorrupt
	}
	binding, err = observeRunClaim(db, owner, claim)
	if binding.claim.TAD {
		// Monitoring creates the claim and its run together. Missing both
		// run records cannot prove an orphaned monitoring process never ran.
		return Run{}, runClaimObservation{}, store.ErrCorrupt
	}
	return Run{}, binding, err
}

func readRun(db recordGetter, owner project.ID, id RunID) (Run, runClaimObservation, error) {
	run, _, err := read(db, runNamespace(owner), string(id), decodeRun)
	if err != nil {
		return Run{}, runClaimObservation{}, err
	}
	binding, err := validateRunReferences(db, run)
	if err != nil {
		return Run{}, runClaimObservation{}, err
	}
	return run, binding, nil
}

func validateRunReferences(db recordGetter, run Run) (runClaimObservation, error) {
	id, _, err := read(db, runBindingNamespace(run.ProjectID), string(run.ClaimID), decodeRunBinding)
	if err != nil || id != run.ID {
		return runClaimObservation{}, store.ErrCorrupt
	}
	if err := validateRunPurpose(db, run); err != nil {
		return runClaimObservation{}, err
	}
	binding, err := observeRunClaim(db, run.ProjectID, run.ClaimID)
	if err != nil {
		return runClaimObservation{}, store.ErrCorrupt
	}
	claim, current := binding.claim, binding.task
	if run.TAD != claim.TAD || run.QACorrectness != claim.QACorrectness || run.QASpecialized != claim.QASpecialized || run.TaskID != claim.TaskID || run.TaskRevision != claim.TaskRevision || run.CreatedAt.Before(claim.ReservedAt) ||
		run.DecisionVersion > current.DecisionVersion || run.PR.Identity != "" && run.PR.Identity != current.PR.Identity {
		return runClaimObservation{}, store.ErrCorrupt
	}
	if run.Skill != claim.Autopilot.Skill {
		return runClaimObservation{}, store.ErrCorrupt
	}
	if run.Skill != "" {
		if run.Phase != claim.Autopilot.Phase || run.TAD || run.Build || run.Investigation || run.qaStage() ||
			run.State == RunLaunchIntended && (run.HarnessAdapter != claim.Autopilot.adapter() || run.TaskID != "" && current.Revision <= run.TaskRevision) {
			return runClaimObservation{}, store.ErrCorrupt
		}
		return binding, nil
	}
	if run.TAD {
		return binding, nil
	}
	revisionGap := current.Revision - run.TaskRevision
	if current.DecisionVersion-run.DecisionVersion > revisionGap {
		return runClaimObservation{}, store.ErrCorrupt
	}
	// For a historical revision, the reservation time bounds the queued
	// subject's update. The decision itself fixes the time of its immediate
	// result. Other editable task fields were outside the run binding.
	subject := Task{
		ProjectID: run.ProjectID, ID: run.TaskID, Revision: run.TaskRevision, ExternalReview: current.ExternalReview,
		Phase: run.Phase, Status: StatusQueued, Plan: run.Plan, PR: run.PR,
		DecisionVersion: run.DecisionVersion, BuildDecisionVersion: run.BuildDecisionVersion,
		LastInvestigationRetry: run.LastInvestigationRetry,
		Split:                  current.Split,
		Title:                  current.Split.Title, // The historical title is unknown.
		CreatedAt:              current.CreatedAt, UpdatedAt: claim.ReservedAt,
	}
	if run.qaRunningStage() {
		subject.Status = StatusRunning
	}
	if current.Revision == run.TaskRevision {
		if run.Phase != current.Phase || run.Plan != current.Plan || run.PR != current.PR ||
			run.DecisionVersion != current.DecisionVersion || run.BuildDecisionVersion != current.BuildDecisionVersion ||
			run.LastInvestigationRetry != current.LastInvestigationRetry {
			return runClaimObservation{}, store.ErrCorrupt
		}
		subject = current
	}
	if !subject.validWorkflow() || run.State == RunLaunchIntended && run.Phase == PhaseBuild && run.BuildDecisionVersion == 0 {
		return runClaimObservation{}, store.ErrCorrupt
	}
	if run.DecisionVersion == 0 {
		if !history.reachesFromOriginWithoutDecisions(subject, claim) {
			return runClaimObservation{}, store.ErrCorrupt
		}
	} else {
		decision, err := readDecision(db, subject, run.DecisionVersion)
		if err != nil || decision.RecordedAt.After(current.UpdatedAt) || decision.investigationRetry() != run.LastInvestigationRetry {
			return runClaimObservation{}, store.ErrCorrupt
		}
		if current.Revision != run.TaskRevision && run.TaskRevision == decision.ReviewedRevision+1 {
			subject.UpdatedAt = decision.RecordedAt
		}
		if !decision.reachesCurrentTaskWithReservation(subject, claim) {
			return runClaimObservation{}, store.ErrCorrupt
		}
	}
	// Equal decision versions bound a decision-free interval. The run pins
	// the workflow subject, while ordinary edits can fill unused revisions.
	// Free placement retains the pinned subject and permits a later position.
	if subject.DecisionVersion == current.DecisionVersion &&
		(subject.Plan != current.Plan || subject.Stopped != current.Stopped ||
			!current.FlowCard && !workflowReachesWithoutDecision(subject, current.PR, revisionGap, func(reached Task) bool {
				return reached.Phase == current.Phase && reached.Status == current.Status &&
					reached.BuildDecisionVersion == current.BuildDecisionVersion
			})) {
		return runClaimObservation{}, store.ErrCorrupt
	}
	return binding, nil
}

func validateRunPurpose(db recordGetter, run Run) error {
	attempt, err := readTADAttempt(db, run.ProjectID, run.ID)
	if run.TAD && (err != nil || run.Investigation || run.Build || run.qaStage() ||
		!run.LaunchIntentAt.Equal(attempt.LaunchAt) || run.HarnessAdapter != "" && run.HarnessAdapter != attempt.adapter()) ||
		!run.TAD && !errors.Is(err, ErrNotFound) {
		return store.ErrCorrupt
	}
	row, err := readInvestigation(db, run.ProjectID, run.ID)
	if run.Investigation && (err != nil || !investigationPhase(run.Phase) || run.HarnessAdapter != "" && run.HarnessAdapter != row.adapter()) ||
		!run.Investigation && !errors.Is(err, ErrNotFound) {
		return store.ErrCorrupt
	}
	build, err := readBuild(db, run.ProjectID, run.ID)
	if run.Build && (err != nil || run.Phase != PhaseBuild || build.TaskID != run.TaskID ||
		run.HarnessAdapter != "" && run.HarnessAdapter != build.adapter()) ||
		!run.Build && !errors.Is(err, ErrNotFound) {
		return store.ErrCorrupt
	}
	qa, err := readQABaseline(db, run.ProjectID, run.ID)
	if run.QABaseline && (err != nil || run.Phase != PhaseQA || qa.TaskID != run.TaskID ||
		qa.Subject.revision() != run.PR || qa.Plan != run.Plan || qa.DecisionVersion != run.DecisionVersion ||
		run.HarnessAdapter != "" && run.HarnessAdapter != qa.adapter()) ||
		!run.QABaseline && !errors.Is(err, ErrNotFound) {
		return store.ErrCorrupt
	}
	review, err := readQAStage(db, run.ProjectID, run.ID, true)
	if run.QACorrectness && (run.QABaseline || err != nil || run.Phase != PhaseQA || review.TaskID != run.TaskID ||
		review.Subject.revision() != run.PR || review.Plan != run.Plan || review.DecisionVersion != run.DecisionVersion ||
		run.HarnessAdapter != "" && run.HarnessAdapter != review.adapter()) ||
		!run.QACorrectness && !errors.Is(err, ErrNotFound) {
		return store.ErrCorrupt
	}
	if run.QASpecialized != "" {
		if !run.QASpecialized.valid() || run.QABaseline || run.QACorrectness || run.Build || run.Investigation || run.Phase != PhaseQA {
			return store.ErrCorrupt
		}
		review, err = readRunQAStage(db, run)
		if err != nil || review.TaskID != run.TaskID || review.Subject.revision() != run.PR ||
			review.Plan != run.Plan || review.DecisionVersion != run.DecisionVersion ||
			run.HarnessAdapter != "" && run.HarnessAdapter != review.adapter() ||
			checkSpecializedDependencies(db, review, false) != nil {
			return store.ErrCorrupt
		}
	}
	if run.qaRunningStage() {
		baseline, err := readQABaseline(db, run.ProjectID, review.BaselineRun)
		if err != nil || !review.usesBaseline(baseline) {
			return store.ErrCorrupt
		}
	}
	return nil
}

type runClaimObservation struct {
	claim   Reservation
	active  Reservation
	head    reservationHead
	task    Task
	control ExecutionControl
}

func observeRunClaim(db recordGetter, owner project.ID, id ClaimID) (runClaimObservation, error) {
	claim, _, err := readClaim(db, owner, id)
	if err != nil {
		return runClaimObservation{}, err
	}
	control, _, err := readProjectExecution(db, owner)
	if err != nil || !validClaimControl(control, claim) {
		return runClaimObservation{}, store.ErrCorrupt
	}
	head, _, err := readReservationHead(db)
	if err != nil {
		return runClaimObservation{}, err
	}
	task, err := readClaimTask(db, head, claim)
	if err != nil {
		return runClaimObservation{}, err
	}
	active, err := validateClaimOwnership(db, head, claim)
	if err != nil {
		return runClaimObservation{}, err
	}
	var seen reservationObservation
	if active.ID != "" {
		seen.active = 1
		seen.noteMutation(active.ReservedAt)
	}
	if claim.Revision == 2 {
		seen.released = 1
		seen.noteMutation(claim.ReleasedAt)
	}
	if err := seen.validate(head); err != nil {
		return runClaimObservation{}, err
	}
	return runClaimObservation{claim: claim, active: active, head: head, task: task, control: control}, nil
}
