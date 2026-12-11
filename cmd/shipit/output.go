package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/service"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
	"github.com/contribyard/shipit/internal/tracking/todoist"
)

const version = "0.1.0-dev"

type helpText string

type versionInfo struct {
	Version string `json:"version"`
}

type daemonStatus struct {
	Status string `json:"status"`
}

type problem struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	exit    int
}

func (p problem) Error() string {
	return p.Message
}

var (
	argumentError = problem{"invalid_arguments", "Invalid arguments. Run shipit help or use --help on the command.", 2}
	backendError  = problem{"unsupported_backend", "Todoist tracking requires a verified binding. Initialize the local project, run shipit todoist login, then shipit project todoist bind.", 1}
	outputError   = problem{"output_error", "Unable to write the command result. Check current state before retrying a write.", 1}
)

func diagnose(err error) problem {
	var cliProblem problem
	var serviceFailure service.Failure
	switch {
	case errors.As(err, &cliProblem):
		return cliProblem
	case errors.As(err, &serviceFailure) && serviceProblems[serviceFailure].exit != 0:
		return serviceProblems[serviceFailure]
	case errors.Is(err, tracking.ErrNativeMissing):
		return problem{"native_missing", "No verified continuation was found. Check the task and prior managed run.", 5}
	case errors.Is(err, tracking.ErrNativeAmbiguous):
		return problem{"native_ambiguous", "Several prior runs can resume. Check session status and specify --run-id.", 6}
	case errors.Is(err, tracking.ErrNativeUnsupported), errors.Is(err, tracking.ErrNativeInvalid):
		return problem{"native_unsupported", "The stored run has no supported exact native session identity. Check its adapter and session evidence.", 4}
	case errors.Is(err, tracking.ErrNativeWorkspace):
		return problem{"native_workspace", "The prior run's owned workspace is unavailable or ambiguous. Inspect its resource journal and Git worktree registration.", 6}
	case errors.Is(err, tracking.ErrNativeBusy), errors.Is(err, daemon.ErrNativeClients):
		return problem{"native_busy", "Shipit cannot start another native session. Check session status and open terminals.", 6}
	case errors.Is(err, harness.ErrNativeUnavailable), errors.Is(err, harness.ErrNativeIncompatible):
		return problem{"native_cli", "The daemon could not find a compatible Codex or Claude Code CLI. Check its PATH and supported versions.", 1}
	case errors.Is(err, daemon.ErrNativeTerminal):
		return problem{"native_terminal", "Open the session from a foreground terminal with TERM and a known window size.", 4}
	case errors.Is(err, daemon.ErrNativeReply):
		return problem{"native_reply_uncertain", "The native session outcome is unknown. Check session status before reopening.", 7}
	case errors.Is(err, daemon.ErrUncertainWrite):
		return problem{"uncertain_write", "The write may have committed. Check current records and revisions before trying again.", 7}
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return problem{"canceled", "The command was interrupted.", 130}
	case errors.Is(err, daemon.ErrUnavailable):
		return problem{"unavailable", "The local daemon is unavailable. Check its runtime directory and foreground process.", 3}
	case errors.Is(err, daemon.ErrUnsafePath), errors.Is(err, store.ErrUnsafeFile):
		return problem{"unsafe_path", "The daemon data directory, runtime directory or socket path is unsafe.", 1}
	case errors.Is(err, daemon.ErrSocketInUse), errors.Is(err, store.ErrLocked):
		return problem{"daemon_in_use", "The runtime directory or database is already in use.", 1}
	case errors.Is(err, daemon.ErrProtocol), errors.Is(err, daemon.ErrInvalidRequest),
		errors.Is(err, daemon.ErrVersion), errors.Is(err, daemon.ErrUnknownMethod):
		return problem{"protocol_error", "The local daemon returned an incompatible response.", 1}
	case errors.Is(err, daemon.ErrRequestTooLarge):
		return problem{"request_too_large", "The request exceeds the local daemon's size limit.", 4}
	case errors.Is(err, daemon.ErrInvalidTransfer):
		return problem{"invalid_transfer", "The artifact input did not match its declared size and SHA-256.", 4}
	case errors.Is(err, daemon.ErrArtifactTooLarge):
		return problem{"artifact_too_large", "The artifact exceeds the local transfer size limit.", 4}
	case errors.Is(err, tracking.ErrArtifactContent):
		return problem{"artifact_content", "The daemon could not store or verify the artifact content.", 1}
	case errors.Is(err, daemon.ErrResponseTooLarge):
		return problem{"response_too_large", "The result exceeds the local daemon's size limit. For a list, use a smaller --limit.", 1}
	case errors.Is(err, daemon.ErrProbeRoute):
		return problem{"deployment_probe_route", "Configure roles.deployment-probe for the registered project or globally, then retry explicit setup.", 4}
	case errors.Is(err, daemon.ErrProbeSource):
		return problem{"deployment_probe_source", "Restore the registered repository and its HEAD, or initialize the intended checkout before setup.", 4}
	case errors.Is(err, daemon.ErrPhaseCapacity):
		return problem{"phase_capacity", "The phase has no free execution slot.", 4}
	case errors.Is(err, tracking.ErrReservationCapacity):
		return problem{"deployment_probe_capacity", "Project or global execution capacity is occupied. Check active work before requesting setup again.", 4}
	case errors.Is(err, daemon.ErrPRBinding):
		return problem{"pr_review_binding", "No usable registered GitHub project binding and daemon credential matched this request.", 4}
	case errors.Is(err, daemon.ErrPRProvider):
		return problem{"pr_review_provider", "Could not verify the exact open GitHub pull. Check provider access and the configured repository identity.", 4}
	case errors.Is(err, tracking.ErrMetricsEvidenceLimit):
		return problem{"metrics_evidence_limit", "The retained project history exceeds the metrics replay limit.", 1}
	case errors.Is(err, tracking.ErrDailyCalendar):
		return problem{"daily_calendar", "The local reporting date has no single continuous UTC interval.", 4}
	case errors.Is(err, tracking.ErrInvalid):
		return problem{"invalid_input", "The tracking operation contains invalid input.", 4}
	case decisionRefusal(err) != (problem{}):
		return decisionRefusal(err)
	case errors.Is(err, tracking.ErrCycle):
		return problem{"cycle", "The relationship would create a completion cycle.", 4}
	case errors.Is(err, tracking.ErrTransition):
		return problem{"transition", "The task's current workflow state does not allow that operation.", 4}
	case errors.Is(err, tracking.ErrNotFound):
		return problem{"not_found", "The requested record was not found in this scope.", 5}
	case errors.Is(err, tracking.ErrInvestigationUnconfirmed):
		return problem{"investigation_unconfirmed", "Shipit could not confirm that the failed investigation's process stopped, so its capacity claim and workspace stay held and the task cannot be returned to shaping, split, repaired or released. " +
			"Inspect the run named by the task's investigation_failure, its interrupted_run inbox entry and its harness output artifacts, then record shipit task decision release-claim for that run.", 6}
	case errors.Is(err, tracking.ErrClaimRunMismatch):
		return problem{"claim_run_mismatch", "The run is not the task's interrupted investigation. Use the run named by the task's investigation_failure.", 6}
	case errors.Is(err, tracking.ErrClaimInboxUnresolved):
		return problem{"claim_inbox_unresolved", "The run's interrupted_run inbox entry is unresolved. Resolve it first, or add --resolve-inbox to resolve it with this decision and note.", 6}
	case errors.Is(err, tracking.ErrInvestigationMismatch):
		return problem{"investigation_mismatch", "The task's failed investigation record does not allow a retry: it is not a published failure, a retry was already recorded, or its failure revision does not match the task and decision history. " +
			"Read the task and its decision list, and inspect the run named by investigation_failure.", 6}
	case errors.Is(err, tracking.ErrConflict):
		return problem{"conflict", "The record already exists or its expected revision, subject or parent differs. Read the current record.", 6}
	case errors.Is(err, config.ErrInvalid), errors.Is(err, config.ErrRead), errors.Is(err, config.ErrHome), errors.Is(err, config.ErrPath):
		return problem{"configuration_error", "Unable to resolve or read Shipit configuration. Check the selected directories and config.json.", 1}
	case errors.Is(err, project.ErrPath), errors.Is(err, project.ErrGitUnavailable),
		errors.Is(err, project.ErrNotRepository), errors.Is(err, project.ErrGitDiscovery):
		return problem{"project_discovery", "Unable to identify a Git worktree. Supply --project-id or select a worktree with --repo.", 1}
	case errors.Is(err, store.ErrCorrupt):
		return problem{"corrupt_store", "The daemon returned a corrupt record or database error.", 1}
	default:
		return problem{"internal_error", "The Shipit operation failed.", 1}
	}
}

// The command has released its resources before writing output. A full
// inherited pipe can block the writer until process exit without preventing
// cancellation or changing descriptor flags shared with the parent.
func writeOutput(ctx context.Context, grace time.Duration, write func() error) error {
	if grace == 0 && ctx.Err() != nil {
		return ctx.Err()
	}
	done := make(chan error, 1)
	go func() { done <- write() }()
	if ctx.Err() == nil {
		select {
		case err := <-done:
			if grace == 0 {
				return errors.Join(err, ctx.Err())
			}
			return err
		case <-ctx.Done():
		}
	}
	if grace != 0 {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case err := <-done:
			return err
		case <-timer.C:
		}
	}
	return ctx.Err()
}

func writeProblem(w io.Writer, err problem, structured bool, serviceState *service.Result) error {
	if structured {
		return writeJSON(w, struct {
			Error   problem         `json:"error"`
			Service *service.Result `json:"service,omitempty"`
		}{err, serviceState})
	}
	if serviceState != nil {
		if serviceState.Action == "install" && serviceState.UnitFile != "" {
			err.Message += " The unit file is on disk."
		}
		if serviceState.Status != "" {
			err.Message += fmt.Sprintf(" Observed service state %s.", serviceState.Status)
		}
	}
	_, writeErr := fmt.Fprintf(w, "shipit: %s\n", err.Message)
	return writeErr
}

func writeResult(w io.Writer, value any, structured bool) error {
	if help, ok := value.(helpText); ok {
		_, err := fmt.Fprint(w, help)
		return err
	}
	if structured {
		return writeJSON(w, value)
	}
	_, err := fmt.Fprint(w, humanResult(value))
	return err
}

func humanResult(value any) string {
	switch result := value.(type) {
	case initResult:
		return formatInit(result)
	case launchResult:
		return formatLaunch(result)
	case skillsSyncResult:
		return formatSkillsSync(result)
	case versionInfo:
		return "shipit " + result.Version + "\n"
	case daemon.Health:
		return fmt.Sprintf("Daemon %s (protocol %d)\n", result.Status, result.Version)
	case service.Result:
		return fmt.Sprintf("User service %s is %s\n", result.Unit, result.Status)
	case daemon.TodoistAuthStatus:
		return formatTodoistAuth(result)
	case todoist.SyncStatus:
		return formatTodoist(result)
	case todoist.IssuePage:
		return formatPage(tracking.Page[todoist.Issue]{Items: result.Issues, NextCursor: result.Next}, formatTodoistIssue)
	case todoist.OperationPage:
		return formatPage(tracking.Page[todoist.OperationStatus]{Items: result.Operations, NextCursor: result.Next}, formatTodoistOperation)
	case daemon.PhaseRunReceipt:
		return fmt.Sprintf("Phase run %s admitted.\n", result.RunID)
	case tracking.FlowView:
		return formatFlow(result)
	case tracking.Project:
		return formatProject(result)
	case tracking.Task:
		return formatTask(result)
	case tracking.CardReceipt:
		return formatTask(result.Task)
	case metricsResult:
		return formatMetricsResult(result)
	case tracking.DailyReport:
		return tracking.FormatDailyReport(result)
	case tracking.PublishedDailyReport:
		return tracking.FormatDailyReport(result.DailyReport) + fmt.Sprintf("Published %s (scheduled %s).\n",
			result.PublishedAt.Format(time.RFC3339Nano), result.ScheduledAt.Format(time.RFC3339Nano))
	case tracking.DailySchedule:
		return formatDailySchedule(result)
	case tracking.TADView:
		return formatTAD(result)
	case tracking.TADPlan:
		return formatTADPlan(result)
	case tracking.TADDecision:
		return formatTADDecision(result)
	case tracking.Page[tracking.TADDecision]:
		return formatPage(result, formatTADDecision)
	case tracking.MergeReceipt:
		return formatMerge(result)
	case tracking.ProbeView:
		return formatProbe(result)
	case tracking.PRIntakeReceipt:
		return formatPRReview(result)
	case tracking.ExecutionControl:
		return formatExecutionControl(result)
	case tracking.NativeStatus:
		return formatNativeStatus(result)
	case tracking.NativeSession:
		return formatNativeSession(result)
	case tracking.InboxEntry:
		return formatInboxEntry(result)
	case tracking.Page[tracking.InboxEntry]:
		return formatPage(result, formatInboxEntry)
	case tracking.Page[tracking.Project]:
		return formatPage(result, formatProject)
	case tracking.Page[tracking.Task]:
		return formatPage(result, formatTask)
	case tracking.Comment:
		return formatComment(result)
	case tracking.Page[tracking.Comment]:
		return formatPage(result, formatComment)
	case tracking.ArtifactVersion:
		return formatArtifact(result)
	case tracking.Page[tracking.ArtifactVersion]:
		return formatPage(result, formatArtifact)
	case daemon.RelationshipChange:
		return formatRelationshipChange(result)
	case daemon.RelationshipSnapshot:
		return fmt.Sprintf("Relationships for task %s (project %s)\n  Parent: %s\n  Children: %v\n  Prerequisites: %v\n  Dependents: %v\n  Graph revision: %s\n",
			result.TaskID, result.ProjectID, result.ParentID, result.ChildIDs, result.DependencyIDs, result.DependentIDs, result.GraphRevision)
	case tracking.SplitReceipt:
		return formatTask(result.Task) + fmt.Sprintf("  Current parent: %s\n", result.ParentID)
	case daemon.DecisionReceipt:
		return formatTask(result.Task) + formatDecision(result.Decision)
	case daemon.ClaimReleaseReceipt:
		return formatTask(result.Task) + formatClaimRelease(result.Release)
	case tracking.HumanDecision:
		return formatDecision(result)
	case tracking.Page[tracking.HumanDecision]:
		return formatPage(result, formatDecision)
	case exportedArtifact:
		return formatArtifact(result.ArtifactVersion) + fmt.Sprintf("Exported to %q\n", result.Path)
	default: // The foreground daemon returns only after shutdown.
		return "Daemon stopped\n"
	}
}

func formatExecutionControl(control tracking.ExecutionControl) string {
	text := fmt.Sprintf("Project %s execution is %s (revision %d)\n", control.ProjectID, control.State, control.Revision)
	if control.Revision == 0 {
		return text
	}
	return text + fmt.Sprintf("  Changed by %q at %s\n", control.Actor, control.UpdatedAt.Format(time.RFC3339Nano))
}

func formatInboxEntry(entry tracking.InboxEntry) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Inbox entry %s (project %s, revision %d)\n  Kind: %s\n  Message: %q\n  Created: %s\n  Updated: %s\n",
		entry.ID, entry.ProjectID, entry.Revision, entry.Kind, entry.Message,
		entry.CreatedAt.Format(time.RFC3339Nano), entry.UpdatedAt.Format(time.RFC3339Nano))
	out.WriteString(formatProvenance(entry.Provenance))
	if entry.TaskID != "" {
		fmt.Fprintf(&out, "  Task: %s\n", entry.TaskID)
	}
	if entry.ActionHint != "" {
		fmt.Fprintf(&out, "  Action hint: %q\n", entry.ActionHint)
	}
	for _, artifact := range entry.Artifacts {
		fmt.Fprintf(&out, "  Artifact: %s (version %d)\n", artifact.ID, artifact.Version)
	}
	if entry.Read == nil {
		out.WriteString("  Unread\n")
	} else {
		fmt.Fprintf(&out, "  Read by %q at %s (revision %d)\n", entry.Read.Actor,
			entry.Read.At.Format(time.RFC3339Nano), entry.Read.Revision)
	}
	if entry.Resolution == nil {
		out.WriteString("  Unresolved\n")
	} else {
		fmt.Fprintf(&out, "  Resolution: %s by %q at %s (revision %d)\n  Note: %q\n",
			entry.Resolution.Disposition, entry.Resolution.Actor, entry.Resolution.At.Format(time.RFC3339Nano),
			entry.Resolution.Revision, entry.Resolution.Note)
	}
	return out.String()
}

func formatProject(p tracking.Project) string {
	return fmt.Sprintf("Project %s (revision %d)\n  Name: %q\n  Description: %q\n", p.ID, p.Revision, p.Name, p.Description)
}

func formatTask(t tracking.Task) string {
	text := fmt.Sprintf("Task %s (project %s, revision %d)\n  Title: %q\n  Description: %q\n  Original report: %q\n  Priority: P%d\n  Labels: %q\n  Phase: %s\n  Status: %s\n",
		t.ID, t.ProjectID, t.Revision, t.Title, t.Description, t.OriginalReport, t.Priority, t.Labels, t.Phase, t.Status)
	if t.Split != (tracking.SplitOrigin{}) {
		text += fmt.Sprintf("  Split from: %s (revision %d) by %q\n  Shared plan: %s (version %d)\n",
			t.Split.ParentID, t.Split.ParentRevision, t.Split.Actor, t.Split.SharedPlan.ArtifactID, t.Split.SharedPlan.Version)
	}
	if d := t.Delivery; d.State != "" {
		text += fmt.Sprintf("  Delivery: %s\n", d.State)
		if d.Aggregate {
			text += "  All implementation children delivered\n"
		}
		if d.DeploymentID != "" {
			text += fmt.Sprintf("  Deployment: %q at revision %s (%s)\n", d.DeploymentID, d.Revision, d.TimeSource)
		}
		if d.Evidence != "" {
			text += fmt.Sprintf("  Delivery evidence: %q\n", d.Evidence)
		}
		if d.Reason != "" {
			text += fmt.Sprintf("  Delivery detail: %s\n", d.Reason)
		}
	}
	return text + formatSubjects(t.Plan, t.PR)
}

func formatRelationshipChange(change daemon.RelationshipChange) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s (project %s) accepted %s\n", change.TaskID, change.ProjectID, change.Action)
	if change.ParentID != "" {
		fmt.Fprintf(&b, "  Parent: %s\n", change.ParentID)
	}
	if change.ExpectedParentID != "" {
		fmt.Fprintf(&b, "  Expected parent: %s\n", change.ExpectedParentID)
	}
	if change.PrerequisiteID != "" {
		fmt.Fprintf(&b, "  Prerequisite: %s\n", change.PrerequisiteID)
	}
	return b.String()
}

func formatDecision(d tracking.HumanDecision) string {
	text := fmt.Sprintf("Decision %d (task %s, project %s)\n  Action: %s\n  Actor: %q\n  Reviewed revision: %d\n  Recorded: %s\n",
		d.Version, d.TaskID, d.ProjectID, d.Action, d.Actor, d.ReviewedRevision, d.RecordedAt.Format(time.RFC3339Nano)) +
		formatSubjects(d.Plan, d.PR)
	if recovery := d.QABaseRecovery; recovery != nil {
		text += fmt.Sprintf("  Invalidated QA baseline: %s\n  Previous base: %s\n  Current base: %s\n  A fresh QA baseline is queued.\n",
			recovery.Baseline.Run, recovery.Previous.Base.SHA, recovery.Current.Base.SHA)
	}
	if d.PRSource != "" {
		text += fmt.Sprintf("  Pinned PR source: %s\n", d.PRSource)
	}
	if d.Handoff != nil {
		text += fmt.Sprintf("  Source: %s in %q\n  Graph revision: %s\n  Prerequisites: %v\n", d.Handoff.SourceCommit,
			d.Handoff.Repository.CommonDir, d.Handoff.GraphRevision, d.Handoff.PrerequisiteIDs)
	}
	return text
}

func formatClaimRelease(r tracking.ClaimRelease) string {
	text := fmt.Sprintf("Claim %s released for run %s by %q at %s (reviewed revision %d)\n  Note: %q\n  Process check: %s in %s\n",
		r.ClaimID, r.RunID, r.Actor, r.RecordedAt.Format(time.RFC3339Nano), r.ReviewedRevision, r.Note,
		r.ProcessCheck.Outcome, r.ProcessCheck.Directory)
	for _, process := range r.ProcessCheck.Processes {
		text += fmt.Sprintf("  Live process confirmed by the operator: pid %d (%q)\n", process.PID, process.Command)
	}
	if r.InboxResolved {
		text += fmt.Sprintf("  Resolved inbox entry %s\n", r.InboxID)
	}
	return text + "  The run's owned workspace is retained.\n"
}

func formatSubjects(plan tracking.PlanVersion, pr tracking.PRRevision) string {
	var b strings.Builder
	if plan != (tracking.PlanVersion{}) {
		fmt.Fprintf(&b, "  Plan: %s (version %d)\n", plan.ArtifactID, plan.Version)
	}
	if pr != (tracking.PRRevision{}) {
		fmt.Fprintf(&b, "  PR: %q (head %q)\n", pr.Identity, pr.Revision)
	}
	return b.String()
}

func formatComment(c tracking.Comment) string {
	return fmt.Sprintf("Comment %s (project %s, task %s)\n  Recorded: %s\n  Body: %q\n", c.ID, c.ProjectID, c.TaskID, c.RecordedAt.Format(time.RFC3339Nano), c.Body) +
		formatProvenance(c.Provenance)
}

func formatArtifact(v tracking.ArtifactVersion) string {
	return fmt.Sprintf("Artifact %s (project %s, task %s, version %d)\n  Recorded: %s\n  Title: %q\n  Size: %d bytes\n  SHA-256: %s\n",
		v.ID, v.ProjectID, v.TaskID, v.Version, v.RecordedAt.Format(time.RFC3339Nano), v.Title, v.Size, v.SHA256) + formatProvenance(v.Provenance)
}

func formatProvenance(p tracking.Provenance) string {
	return fmt.Sprintf("  Source: %s\n  Author: %q\n  Reference: %q\n", p.Source, p.Author, p.Reference)
}

func formatPage[T any](page tracking.Page[T], format func(T) string) string {
	var text strings.Builder
	for _, item := range page.Items {
		text.WriteString(format(item))
	}
	if len(page.Items) == 0 {
		text.WriteString("No records\n")
	}
	if page.NextCursor != "" {
		fmt.Fprintf(&text, "Next cursor: %q\n", page.NextCursor)
	}
	return text.String()
}

func writeJSON(w io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	// Keep machine-readable text lossless when it is also sent to a terminal.
	// JSON already escapes ASCII controls, but permits Unicode controls and
	// formatting characters verbatim.
	var safe strings.Builder
	safe.Grow(len(data) + 1)
	for _, r := range string(data) {
		if unicode.IsPrint(r) {
			safe.WriteRune(r)
			continue
		}
		for _, unit := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&safe, "\\u%04x", unit)
		}
	}
	safe.WriteByte('\n')
	_, err = io.WriteString(w, safe.String())
	return err
}
