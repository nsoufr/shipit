package tracking

import (
	json "encoding/json/v2"
	"errors"
	"math"
	"reflect"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	harnessAuditNamespace = "execution.harness"
	harnessReleaseActor   = "daemon harness runner"
)

type HarnessOutcome string

const (
	HarnessSucceeded           HarnessOutcome = "succeeded"
	HarnessInteractiveReported HarnessOutcome = "interactive_reported"
	HarnessReportedFailure     HarnessOutcome = "reported_failure"
	HarnessExitFailed          HarnessOutcome = "exit_failed"
	HarnessMissingResult       HarnessOutcome = "missing_result"
	HarnessInvalidOutput       HarnessOutcome = "invalid_output"
	HarnessStartFailed         HarnessOutcome = "start_failed"
	HarnessCanceled            HarnessOutcome = "canceled"
	HarnessTimedOut            HarnessOutcome = "timed_out"
	HarnessUncertain           HarnessOutcome = "uncertain"
)

type HarnessOutput struct {
	Artifact    *ArtifactVersion `json:"artifact,omitempty"`
	Truncated   bool             `json:"truncated,omitempty"`
	Redacted    bool             `json:"redacted,omitempty"`
	Unavailable bool             `json:"unavailable,omitempty"`
}

// HarnessCompletion reports locally observed process behavior and untrusted
// normalized output. ExitCode is absent without a wait status and -1 when the
// child was signaled. Only the trusted launch owner may publish this record.
type HarnessCompletion struct {
	Outcome      HarnessOutcome      `json:"outcome"`
	ExitCode     *int                `json:"exit_code,omitempty"`
	Observations []harness.EventKind `json:"observations,omitempty"`
	Result       *harness.Result     `json:"result,omitempty"`
	Stdout       HarnessOutput       `json:"stdout,omitzero"`
	Stderr       HarnessOutput       `json:"stderr,omitzero"`
	// A valid harness result remains evidence even if the daemon could not
	// reverify its original worktree when the run ended, so the run cannot be
	// reopened.
	NativeWorkspaceUnavailable bool `json:"native_workspace_unavailable,omitempty"`
}

// HarnessExecution describes the managed attempt. A nil Completion means no
// durable process outcome is available. Capacity is released in the same
// transaction as a completion other than uncertain. Resources are independent.
type HarnessExecution struct {
	ProjectID          project.ID         `json:"project_id"`
	RunID              RunID              `json:"run_id"`
	TaskID             TaskID             `json:"task_id"`
	ClaimID            ClaimID            `json:"claim_id"`
	Adapter            string             `json:"adapter"`
	ResourceRevision   uint64             `json:"resource_revision"`
	IntendedAt         time.Time          `json:"intended_at"`
	FinishedAt         time.Time          `json:"finished_at,omitzero"`
	Completion         *HarnessCompletion `json:"completion,omitempty"`
	InteractiveStarted bool               `json:"interactive_started,omitempty"`
	CapacityReleased   bool               `json:"capacity_released,omitempty"`
}

// HarnessLaunch is a one-time grant delivered only to the code that committed
// intent. A store read, subprocess output or IPC call cannot reconstruct it.
type HarnessLaunch struct {
	run              Run
	resourceRevision uint64
}

type harnessLaunchSpec struct {
	adapter          string
	resourceRevision uint64
	interactive      bool
}

// RecordHarnessLaunch adds the exact managed attempt to the launch-intent
// transaction. The caller must verify the ready bundle and consume a granted
// launch immediately. No replay returns a grant.
func (l *Local) RecordHarnessLaunch(owner project.ID, id RunID, revision, resourceRevision uint64, adapter string, proofs DependencyProofReader) (Run, HarnessLaunch, error) {
	return l.recordHarnessLaunch(owner, id, revision, resourceRevision, adapter, proofs, false)
}

func (l *Local) RecordInteractiveLaunch(owner project.ID, id RunID, revision, resourceRevision uint64) (HarnessLaunch, error) {
	_, grant, err := l.recordHarnessLaunch(owner, id, revision, resourceRevision, "codex", nil, true)
	return grant, err
}

func (l *Local) recordHarnessLaunch(owner project.ID, id RunID, revision, resourceRevision uint64, adapter string, proofs DependencyProofReader, interactive bool) (Run, HarnessLaunch, error) {
	if !harness.ValidAdapter(adapter) || resourceRevision == 0 {
		return Run{}, HarnessLaunch{}, ErrInvalid
	}
	run, granted, err := l.recordLaunchIntent(owner, id, revision, proofs, &harnessLaunchSpec{adapter, resourceRevision, interactive})
	if err != nil {
		return Run{}, HarnessLaunch{}, err
	}
	if !granted {
		return Run{}, HarnessLaunch{}, ErrConflict
	}
	return run, HarnessLaunch{run, resourceRevision}, nil
}

func newHarnessExecution(run Run, resourceRevision uint64) HarnessExecution {
	return HarnessExecution{
		RunID: run.ID, ProjectID: run.ProjectID, ClaimID: run.ClaimID, TaskID: run.TaskID,
		Adapter: run.HarnessAdapter, ResourceRevision: resourceRevision, IntendedAt: run.LaunchIntentAt,
	}
}

func harnessNamespace(owner project.ID) string { return harnessAuditNamespace + "." + string(owner) }

func harnessWrite(execution HarnessExecution) (store.Change, store.NewEvent, error) {
	raw, err := json.Marshal(execution)
	return store.Change{Namespace: harnessNamespace(execution.ProjectID), Key: string(execution.RunID), Value: raw},
		store.NewEvent{Namespace: harnessAuditNamespace, Data: raw}, err
}

func readHarnessRow(db recordGetter, owner project.ID, id RunID) (HarnessExecution, error) {
	row, _, err := read(db, harnessNamespace(owner), string(id), decodeHarnessRow)
	return row, err
}

func decodeHarnessRow(namespace, key string, raw []byte) (HarnessExecution, error) {
	var execution HarnessExecution
	if json.Unmarshal(raw, &execution, json.RejectUnknownMembers(true)) != nil ||
		harnessNamespace(execution.ProjectID) != namespace || string(execution.RunID) != key {
		return HarnessExecution{}, store.ErrCorrupt
	}
	return execution, nil
}

// GetHarnessExecution reads the bounded attempt record for its exact run.
func (l *Local) GetHarnessExecution(owner project.ID, id RunID) (HarnessExecution, error) {
	if !owner.Valid() || !id.Valid() {
		return HarnessExecution{}, ErrInvalid
	}
	var execution HarnessExecution
	err := l.db.ReadRecords(func(view store.RecordView) error {
		run, binding, err := readRun(view, owner, id)
		if err != nil {
			return err
		}
		execution, err = readHarnessExecution(view, run, binding.claim)
		return err
	})
	return execution, err
}

func readHarnessExecution(db recordGetter, run Run, claim Reservation) (HarnessExecution, error) {
	var bundle RunResources
	return readHarnessExecutionWithResources(db, run, claim, &bundle)
}

func readHarnessExecutionWithResources(db recordGetter, run Run, claim Reservation, resources *RunResources) (HarnessExecution, error) {
	row, err := readHarnessRow(db, run.ProjectID, run.ID)
	if err != nil {
		if run.HarnessAdapter == "" {
			return HarnessExecution{}, err
		}
		return HarnessExecution{}, inboxReferenceError(err)
	}
	bundle, err := readRunResources(db, run.ProjectID, run.ID)
	if err != nil {
		return HarnessExecution{}, inboxReferenceError(err)
	}
	if run.HarnessAdapter == "" || run.State != RunLaunchIntended || row.RunID != run.ID || row.TaskID != run.TaskID ||
		row.ClaimID != run.ClaimID || row.Adapter != run.HarnessAdapter || !row.IntendedAt.Equal(run.LaunchIntentAt) ||
		row.ResourceRevision != 2 || bundle.Revision < row.ResourceRevision || bundle.Worktree == nil {
		return HarnessExecution{}, store.ErrCorrupt
	}
	*resources = bundle
	// Without positive stop evidence the claim stays active, unless an
	// operator's recorded release of this exact run accounts for it.
	held := claim.Revision == 1 || !row.CapacityReleased && operatorReleasedClaim(db, row, claim)
	if row.Completion == nil {
		if !held || bundle.State != ResourcesReady || !row.FinishedAt.IsZero() || row.CapacityReleased {
			return HarnessExecution{}, store.ErrCorrupt
		}
		return row, nil
	}
	if !validInboxTime(row.FinishedAt) || row.FinishedAt.Before(row.IntendedAt) ||
		row.CapacityReleased != (row.Completion.Outcome != HarnessUncertain) ||
		row.CapacityReleased && (claim.Revision != 2 || claim.ReleasedBy != harnessReleaseActor) ||
		!row.CapacityReleased && (!held || bundle.State != ResourcesReady) {
		return HarnessExecution{}, store.ErrCorrupt
	}
	if err := validateHarnessCompletion(db, row, *row.Completion); err != nil {
		if errors.Is(err, ErrInvalid) {
			err = store.ErrCorrupt
		}
		return HarnessExecution{}, inboxReferenceError(err)
	}
	return row, nil
}

// FinishHarnessExecution only accepts the live grant from RecordHarnessLaunch.
// The daemon calls it from its Start/Wait path, never from harness output or an
// exposed endpoint. A known CAS conflict may be retried, with no new invocation.
func (l *Local) FinishHarnessExecution(launch HarnessLaunch, completion HarnessCompletion) (HarnessExecution, error) {
	if launch.run.HarnessAdapter == "" {
		return HarnessExecution{}, ErrInvalid
	}
	for range 32 {
		execution, err := l.finishHarnessExecution(launch, completion)
		if !errors.Is(err, store.ErrConflict) {
			return execution, err
		}
	}
	return HarnessExecution{}, ErrConflict
}

func (l *Local) finishHarnessExecution(launch HarnessLaunch, completion HarnessCompletion) (HarnessExecution, error) {
	var observed eligibilityRecords
	var row HarnessExecution
	var binding runClaimObservation
	var cardChanges []store.Change
	var cardEvents []store.NewEvent
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		run, current, err := readRun(&observed, launch.run.ProjectID, launch.run.ID)
		if err != nil {
			return err
		}
		binding = current
		row, err = readHarnessExecution(&observed, run, binding.claim)
		if err != nil {
			return err
		}
		if run != launch.run || row.ResourceRevision != launch.resourceRevision {
			return ErrConflict
		}
		if row.Completion != nil {
			if !reflect.DeepEqual(*row.Completion, completion) {
				return ErrConflict
			}
			return nil
		}
		if completion.Outcome != HarnessUncertain {
			usage, err := readReservationUsage(view, binding.head, run.ProjectID, binding.claim.activeSubject(), time.Time{})
			if err != nil || usage.task != run.ClaimID {
				return errors.Join(store.ErrCorrupt, err)
			}
		}
		if err := validateHarnessCompletion(&observed, row, completion); err != nil {
			return err
		}
		if run.Skill != "" && run.TaskID != "" {
			uncertain := completion.Outcome == HarnessUncertain
			crashed := completion.ExitCode == nil || *completion.ExitCode != 0 || uncertain ||
				completion.Outcome == HarnessCanceled || completion.Outcome == HarnessTimedOut
			revision, notice := autopilotCompletionSubject(run, uncertain)
			if row.InteractiveStarted {
				revision++
			}
			policy := cardExitPolicy{knownExit: !uncertain, phase: run.Phase}
			// A harness result describes the process. Only task report can
			// supply the terminal card outcome checked by cardRunWrites.
			switch completion.Outcome {
			case HarnessSucceeded, HarnessReportedFailure, HarnessExitFailed, HarnessMissingResult, HarnessInvalidOutput, HarnessTimedOut:
				policy.retry = binding.claim.Autopilot.Retry
			}
			cardChanges, cardEvents, err = l.cardRunWrites(&observed, run.ProjectID, run.TaskID, run.ID, revision, crashed, notice, policy)
		}
		return err
	})
	if err != nil || row.Completion != nil {
		return row, err
	}

	at, err := l.executionMutationTime()
	if err != nil {
		return HarnessExecution{}, err
	}
	row.FinishedAt, row.Completion = laterTime(at, row.IntendedAt), &completion
	row.CapacityReleased = completion.Outcome != HarnessUncertain
	change, event, err := harnessWrite(row)
	changes, events := append(cardChanges, change), append(cardEvents, event)
	if row.CapacityReleased {
		head := binding.head
		if head.Generation == math.MaxUint64 {
			return HarnessExecution{}, ErrConflict
		}
		head, claim := releaseReservation(head, binding.claim, laterTime(at, head.UpdatedAt), harnessReleaseActor)
		released, audit, reservationErr := reservationWrite(head, claim, false)
		err = errors.Join(err, reservationErr)
		changes, events = append(changes, released...), append(events, audit)
	}
	if err == nil {
		err = l.db.WriteIf(observed.conditions, changes, events)
	}
	if err != nil {
		return HarnessExecution{}, err
	}
	return row, nil
}

func laterTime(first, second time.Time) time.Time {
	if first.Before(second) {
		return second
	}
	return first
}

func validateHarnessCompletion(db recordGetter, row HarnessExecution, c HarnessCompletion) error {
	if c.Outcome == HarnessInteractiveReported && (!row.InteractiveStarted || c.Result != nil && c.Result.Status != harness.ResultSuccess) {
		return ErrInvalid
	}
	count := len(c.Observations)
	if !validHarnessOutcome(c) || count > harness.MaxObservations+1 ||
		count > harness.MaxObservations && c.Observations[count-1] != harness.EventLimit {
		return ErrInvalid
	}
	results, invalid := 0, c.Stdout.Truncated
	for i, event := range c.Observations {
		switch event {
		case harness.EventProgress, harness.EventUnknown, harness.EventOversizedProgress:
		case harness.EventResult:
			results++
		case harness.EventMalformed, harness.EventPartial, harness.EventOversized:
			invalid = true
		case harness.EventLimit:
			if i != harness.MaxObservations || i != count-1 {
				return ErrInvalid
			}
			invalid = true
		default:
			return ErrInvalid
		}
	}
	if c.Result != nil && (results != 1 || invalid || !c.Result.Valid()) {
		return ErrInvalid
	}
	if c.NativeWorkspaceUnavailable && (c.Outcome == HarnessUncertain || c.Result == nil ||
		!harness.IsNativeAdapter(row.Adapter) || harness.NativeSessionID(c.Result.Continuation.SessionID) == "") {
		return ErrInvalid
	}
	streams := []struct {
		title  string
		output HarnessOutput
	}{{"Harness stdout", c.Stdout}, {"Harness stderr", c.Stderr}}
	for _, stream := range streams {
		output := stream.output
		if output.Artifact == nil {
			if c.Outcome != HarnessStartFailed && !output.Unavailable {
				return ErrInvalid
			}
			continue
		}
		if output.Unavailable || output.Artifact.Version != 1 || !output.Artifact.Valid() {
			return ErrInvalid
		}
		_, _, headErr := readArtifactHead(db, row.ProjectID, row.TaskID, output.Artifact.ID)
		version, _, versionErr := readArtifactVersion(db, row.ProjectID, row.TaskID, output.Artifact.ID, 1)
		if err := errors.Join(headErr, versionErr); err != nil {
			return err
		}
		provenance := Provenance{Source: SourceHarness, Author: row.Adapter, Reference: string(row.RunID)}
		if version.ArtifactVersion != *output.Artifact || version.Title != stream.title || version.Provenance != provenance ||
			version.Size > harness.MaxCaptureBytes {
			return ErrInvalid
		}
	}
	return nil
}

func validHarnessOutcome(c HarnessCompletion) bool {
	if c.Outcome == HarnessStartFailed {
		return c.ExitCode == nil && c.Result == nil && len(c.Observations) == 0 &&
			c.Stdout == (HarnessOutput{}) && c.Stderr == (HarnessOutput{})
	}
	if c.ExitCode == nil {
		return c.Outcome == HarnessUncertain
	}
	exit := *c.ExitCode
	if exit < -1 || exit > 255 {
		return false
	}
	switch c.Outcome {
	case HarnessUncertain, HarnessCanceled, HarnessTimedOut, HarnessInteractiveReported:
		return true
	case HarnessExitFailed:
		return exit != 0
	case HarnessSucceeded:
		return exit == 0 && c.Result != nil && c.Result.Status == harness.ResultSuccess
	case HarnessReportedFailure:
		return exit == 0 && c.Result != nil && c.Result.Status == harness.ResultFailure
	case HarnessMissingResult, HarnessInvalidOutput:
		return exit == 0 && c.Result == nil
	default:
		return false
	}
}
