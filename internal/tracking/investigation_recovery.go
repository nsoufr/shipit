package tracking

import (
	"context"
	"errors"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// CheckInvestigationRunPurposes checks canonical runs, including released
// attempts that the active claim recovery pass cannot see.
func (l *Local) CheckInvestigationRunPurposes(ctx context.Context) error {
	return l.db.ReadRecords(func(view store.RecordView) error {
		return checkInvestigationRunPurposes(ctx, view)
	})
}

func checkInvestigationRunPurposes(ctx context.Context, view store.RecordView) error {
	for request := (PageRequest{}); ; {
		projects, err := list(view, projectNamespace, request, func(key string) bool { return project.ID(key).Valid() }, decodeProject)
		if err != nil {
			return err
		}
		for _, p := range projects.Items {
			if err := checkProjectInvestigationRuns(ctx, view, p.ID); err != nil {
				return err
			}
		}
		if projects.NextCursor == "" {
			return nil
		}
		request.Cursor = projects.NextCursor
	}
}

func checkProjectInvestigationRuns(ctx context.Context, view store.RecordView, owner project.ID) error {
	for request := (PageRequest{}); ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		runs, err := list(view, runNamespace(owner), request, func(key string) bool { return RunID(key).Valid() }, decodeRun)
		if err != nil {
			return err
		}
		for _, run := range runs.Items {
			if err := validateRunPurpose(view, run); err != nil {
				return err
			}
		}
		if runs.NextCursor == "" {
			return nil
		}
		request.Cursor = runs.NextCursor
	}
}

// CheckInvestigationHandoff validates the durable publication on startup.
// Native selection also checks the workspace is still available for resume.
func (l *Local) CheckInvestigationHandoff(owner project.ID, id RunID) error {
	return l.db.ReadRecords(func(view store.RecordView) error {
		run, binding, err := readRun(view, owner, id)
		if err != nil {
			return inboxReferenceError(err)
		}
		row, err := readInvestigation(view, owner, id)
		if err != nil {
			return inboxReferenceError(err)
		}
		return checkRecordedInvestigationHandoff(view, run, binding, row)
	})
}

func checkRecordedInvestigationHandoff(db recordGetter, run Run, binding runClaimObservation, row Investigation) error {
	execution, err := readHarnessExecution(db, run, binding.claim)
	if err != nil {
		return err
	}
	return validateInvestigationHandoff(db, run, binding.task, row, execution)
}

func validateInvestigationHandoff(db recordGetter, run Run, task Task, row Investigation, execution HarnessExecution) error {
	if row.Outcome != InvestigationHandoff || !execution.CapacityReleased || execution.Completion.Outcome != HarnessSucceeded ||
		row.TransitionRevision <= run.TaskRevision || row.TransitionRevision > task.Revision ||
		row.TransitionRevision-run.TaskRevision != run.investigationFinalDistance() ||
		task.DecisionVersion-run.DecisionVersion > task.Revision-row.TransitionRevision ||
		task.DecisionVersion == run.DecisionVersion && (task.Phase != PhaseShaping || task.Status != StatusWaitingForUser) ||
		task.Revision == row.TransitionRevision && task.PR != run.PR {
		return store.ErrCorrupt
	}
	result := execution.Completion.Result
	if result == nil || harness.NativeSessionID(result.Continuation.SessionID) == "" || result.Continuation.Context != "" {
		return store.ErrCorrupt
	}
	entry, _, err := read(db, inboxNamespace(run.ProjectID), string(run.ClaimID), decodeInboxEntry)
	if err != nil || entry.Kind != InboxShapingHandoff || entry.TaskID != run.TaskID || entry.ActionHint != investigationHandoffAction(run) ||
		entry.Provenance != (Provenance{Source: SourceUnknown, Author: investigationActor, Reference: string(run.ID)}) ||
		len(entry.Artifacts) == 0 || entry.Artifacts[0] != (InboxArtifactRef{ID: ArtifactID(run.ClaimID), Version: 1}) {
		return store.ErrCorrupt
	}
	return errors.Join(
		checkInvestigationSummary(db, run),
		checkInvestigationEvidenceRefs(db, run, entry.Artifacts[1:]),
	)
}

func checkInvestigationSummary(db recordGetter, run Run) error {
	id := ArtifactID(run.ClaimID)
	if _, _, err := readArtifactHead(db, run.ProjectID, run.TaskID, id); err != nil {
		return inboxReferenceError(err)
	}
	artifact, _, err := readArtifactVersion(db, run.ProjectID, run.TaskID, id, 1)
	if err != nil || artifact.Provenance != investigationEvidenceProvenance(run) {
		return store.ErrCorrupt
	}
	return nil
}
