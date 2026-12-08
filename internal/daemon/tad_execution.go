package daemon

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

func tadRoute(local *tracking.Local, settings config.Config, owner project.ID, schedule tracking.TADSchedule) (config.Route, config.BuildSCM, string) {
	selected, _ := settings.Project(owner)
	route := selected.Roles["tad"]
	binding, ok := settings.BuildBinding(owner)
	switch {
	case selected.Backend != config.Local || route.Harness == "":
		return route, binding, "Configure an explicit roles.tad harness for this local project."
	case !ok || binding.Repository != schedule.Subject.Pull.Repository:
		return route, binding, "Restore the trusted SCM binding for the exact delivered repository."
	case os.Getenv(binding.TokenEnv) == "":
		return route, binding, "Provide the trusted SCM credential for the exact deployed checkout."
	}
	if _, err := local.GetProjectRepository(owner); err != nil {
		return route, binding, "Restore the registered Git checkout for the delivered repository."
	}
	return route, binding, ""
}

func (w *tadWorker) tick(ctx context.Context, attempts *sync.WaitGroup) error {
	settings, err := w.reconcileTADSchedule(ctx)
	if err != nil || w.runner == nil {
		return err
	}
	return w.local.VisitTADReady(ctx, func(view tracking.TADView) error {
		schedule := view.Schedule
		route, binding, gap := tadRoute(w.local, settings, view.ProjectID, *schedule)
		if gap != "" {
			return nil
		}
		for i, job := range schedule.Jobs {
			if job.State != tracking.TADScheduled && job.State != tracking.TADRequested {
				continue
			}
			attempt, err := w.local.Reservations(settings).BeginTAD(view.ProjectID, view.TaskID, schedule.ID, i+1, route)
			switch {
			case errors.Is(err, tracking.ErrConflict):
				continue
			case errors.Is(err, tracking.ErrReservationCapacity), errors.Is(err, tracking.ErrNotFound):
				return nil
			case err != nil:
				return err
			}
			attempts.Go(func() {
				if err := w.executeTAD(ctx, view, attempt, binding); err != nil && ctx.Err() == nil {
					log.Printf("shipit: monitoring run %s requires reconciliation", attempt.RunID)
				}
			})
			break
		}
		return nil
	})
}

func (w *tadWorker) executeTAD(ctx context.Context, view tracking.TADView, attempt tracking.TADAttempt, binding config.BuildSCM) error {
	reason, readings := w.observeTAD(ctx, view, attempt, binding)
	if err := w.local.FinishTAD(view.ProjectID, attempt.RunID, reason, readings); err != nil {
		return err
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return w.cleanupTAD(cleanup, view.ProjectID, attempt.RunID)
}

func (w *tadWorker) cleanupTAD(ctx context.Context, owner project.ID, run tracking.RunID) error {
	_, err := w.runner.resources.Release(ctx, owner, run)
	if errors.Is(err, tracking.ErrNotFound) || errors.Is(err, tracking.ErrConflict) {
		return nil
	}
	if err != nil {
		return err
	}
	return w.local.ClearTADCleanup(owner, run)
}

func (w *tadWorker) recover(ctx context.Context) error {
	if w.runner == nil {
		return nil
	}
	if err := w.local.VisitPendingTAD(ctx, func(owner project.ID, id tracking.RunID) error {
		reason, readings, err := w.recoverTADResult(ctx, owner, id)
		if err != nil {
			return err
		}
		return w.local.FinishTAD(owner, id, reason, readings)
	}); err != nil {
		return err
	}
	return w.local.VisitTADCleanup(ctx, func(owner project.ID, id tracking.RunID) error {
		err := w.cleanupTAD(ctx, owner, id)
		if errors.Is(err, ErrWorkspaceDirty) || errors.Is(err, ErrWorkspaceOwnership) {
			log.Printf("shipit: monitoring run %s retained an unsafe-to-remove workspace", id)
			return nil
		}
		return err
	})
}

func (w *tadWorker) recoverTADResult(ctx context.Context, owner project.ID, id tracking.RunID) (string, []tracking.TADObservation, error) {
	run, err := w.local.GetRun(owner, id)
	if err != nil {
		return "", nil, err
	}
	if run.State == tracking.RunPrepared {
		return "Shipit restarted before monitoring launch was authorized.", nil, nil
	}
	execution, err := w.runner.Get(owner, id)
	if err != nil {
		return "", nil, err
	}
	if !execution.CapacityReleased {
		return "Shipit cannot confirm that the monitoring process stopped.", nil, nil
	}
	view, viewErr := w.local.InspectTADRun(owner, id)
	resources, resourceErr := w.runner.resources.Get(owner, id)
	if err := errors.Join(viewErr, resourceErr); err != nil {
		return "", nil, err
	}
	reason, readings := w.tadEvidence(ctx, view, resources.Worktree, execution)
	return reason, readings, nil
}

func (w *tadWorker) observeTAD(ctx context.Context, view tracking.TADView, attempt tracking.TADAttempt, binding config.BuildSCM) (string, []tracking.TADObservation) {
	owner, id := view.ProjectID, attempt.RunID
	revision := view.Schedule.Subject.MergedRevision
	repo := project.Identity{ID: owner, CommonDir: attempt.Repository.CommonDir}
	token := os.Getenv(binding.TokenEnv)
	if token == "" || !repo.VerifyCommonDir() {
		return "The trusted credential or registered checkout is unavailable.", nil
	}
	git, err := openOwnedRemoteGit(ctx, w.runner.resources.dataDir, w.cfg.BuildTransport, repo.CommonDir, binding.Repository, token)
	if err != nil {
		return "The exact deployed repository is unavailable.", nil
	}
	fetchErr := git.fetchTADRevision(ctx, revision)
	git.close()
	if fetchErr != nil {
		return "The exact deployed revision could not be fetched.", nil
	}
	workspace, err := w.runner.resources.acquireSource(ctx, repo, id, revision, nil)
	if err != nil {
		return "The exact deployed checkout could not be prepared.", nil
	}
	if err := w.verifyTADSource(ctx, view); err != nil {
		return "The exact released or reviewed source artifact could not be verified.", nil
	}
	prompt := tadPrompt(view, attempt, workspace.Worktree)
	if strings.Contains(prompt, token) {
		return "The reviewed monitoring input could not be supplied safely.", nil
	}
	invocation, err := w.tadInvocation(ctx, attempt.Route, prompt, token)
	if err != nil {
		return "The configured native route or foreground capability is unavailable.", nil
	}
	invocation.Timeout = 5 * time.Minute
	execution, err := w.runner.Execute(ctx, owner, id, 1, invocation, nil)
	if err != nil {
		return "The managed native launch or completion could not be verified.", nil
	}
	return w.tadEvidence(ctx, view, workspace.Worktree, execution)
}

func (w *tadWorker) tadInvocation(ctx context.Context, route config.Route, prompt, token string) (harness.Invocation, error) {
	if route.Harness == config.Codex {
		return w.buildInvocation(ctx, route, prompt, token)
	}
	adapter, err := harness.DiscoverClaude(ctx, w.cfg.nativeClaudePath)
	if err != nil {
		return harness.Invocation{}, err
	}
	return adapter.Invocation(harness.ClaudeRequest{Model: route.Model, Permission: harness.ClaudeAcceptEdits,
		Prompt: prompt, Timeout: 5 * time.Minute, SensitiveValues: []string{token}, PartialToolDenials: true})
}

func (w *tadWorker) tadEvidence(ctx context.Context, view tracking.TADView, workspace string, execution tracking.HarnessExecution) (string, []tracking.TADObservation) {
	if !execution.CapacityReleased || execution.Completion.Outcome != tracking.HarnessSucceeded {
		return fmt.Sprintf("The managed native outcome was %s.", execution.Completion.Outcome), nil
	}
	run, err := w.local.GetRun(execution.ProjectID, execution.RunID)
	if err != nil || w.runner.resources.verifyQAWorkspace(ctx, run) != nil {
		return "The detached deployed checkout could not be verified after the native execution.", nil
	}
	stream, _, gap := (qaBaselineWorker{builder: w.builder}).qaNativeStream(ctx, run, *execution.Completion)
	if gap != "" {
		return gap, nil
	}
	answer, err := primaryInvestigationText([]byte(stream), execution.Adapter, execution.Completion.Result.Continuation.SessionID, workspace)
	if err != nil {
		return "The primary native result could not be verified.", nil
	}
	readings, ok := parseTADReadings(answer, stream, execution.Adapter, workspace, view.Schedule.Subject.MergedRevision, view.Plan.Checks)
	if !ok {
		return "The primary native result did not provide a valid monitoring receipt index.", nil
	}
	return "", readings
}

func (w *tadWorker) verifyTADSource(ctx context.Context, view tracking.TADView) error {
	source := view.Plan.Source
	pinned := source.ReleasePlan
	if source.ReleaseDecision == 0 {
		pinned = tracking.PlanVersion{ArtifactID: source.QAReport.ID, Version: source.QAReport.Version}
	}
	_, err := w.readBuildArtifact(ctx, tracking.Task{ProjectID: view.ProjectID}, view.TaskID, pinned, 64<<10)
	return err
}

func (g buildGit) fetchTADRevision(ctx context.Context, revision string) error {
	if _, err := g.command(ctx, "fetch", "--refetch", "--no-tags", "--no-write-fetch-head", "--no-auto-gc",
		"--", g.remote, revision+":refs/shipit/tad/deployed"); err != nil {
		return err
	}
	actual, err := g.object(ctx, "rev-parse", "--verify", "refs/shipit/tad/deployed^{commit}")
	if err != nil || actual != revision {
		return errBuildGit
	}
	return nil
}

func tadPrompt(view tracking.TADView, attempt tracking.TADAttempt, workspace string) string {
	s := view.Schedule
	input, _ := json.Marshal(struct {
		Plan        *tracking.TADPlan        `json:"reviewed_plan"`
		Subject     tracking.DeliverySubject `json:"delivered_subject"`
		Deployment  string                   `json:"deployment_id"`
		DeliveryRun tracking.RunID           `json:"delivery_run_id"`
		Attempt     tracking.TADAttempt      `json:"attempt"`
	}{view.Plan, s.Subject, s.DeploymentID, s.Attempt, attempt})
	var prompt strings.Builder
	fmt.Fprintf(&prompt, "%s\nReviewed monitoring input:\n%s\n\nUse these exact foreground wrappers for the named checks:\n", skills.TADGuide(), input)
	for _, check := range view.Plan.Checks {
		fmt.Fprintf(&prompt, "%q\n%s\n", check.ID, qaWrappedCommand(check.Command, workspace, s.Subject.MergedRevision))
	}
	return prompt.String()
}

type tadToolIndex struct {
	ID     string `json:"id"`
	ToolID string `json:"tool_id"`
}

func parseTADReadings(answer, stream, adapter, workspace, revision string, checks []tracking.TADCheck) ([]tracking.TADObservation, bool) {
	var report struct {
		Checks []tadToolIndex `json:"checks"`
	}
	if len(answer) > 4096 || json.Unmarshal([]byte(answer), &report, json.RejectUnknownMembers(true)) != nil ||
		report.Checks == nil || len(report.Checks) > len(checks) {
		return nil, false
	}
	reported := make(map[string]string, len(report.Checks))
	used := make(map[string]bool, len(report.Checks))
	for _, check := range report.Checks {
		if len(check.ID) == 0 || len(check.ID) > 64 || len(check.ToolID) == 0 || len(check.ToolID) > 128 ||
			reported[check.ID] != "" || used[check.ToolID] {
			return nil, false
		}
		reported[check.ID], used[check.ToolID] = check.ToolID, true
	}
	receipts, commands := qaToolReceipts([]byte(stream), adapter)
	denied, valid := tadDeniedToolIDs(stream, adapter, workspace, revision, checks)
	if !valid {
		return nil, false
	}
	readings := make([]tracking.TADObservation, 0, len(checks))
	for _, check := range checks {
		id := reported[check.ID]
		delete(reported, check.ID)
		reading := tracking.TADObservation{Check: check.ID}
		receipt, found := receipts[id]
		if denied[id] {
			reading.Reason = "The native provider denied this approved check."
		} else if !found || !validQAReceiptCommand(receipt.Command, commands[id], adapter, check.Command, workspace, revision) {
			reading.Reason = "The exact approved foreground tool execution could not be verified."
		} else {
			reading.ToolID = id
			value, reason := tadReading(receipt.Output)
			reading.Reading, reading.Reason = value, reason
		}
		readings = append(readings, reading)
	}
	return readings, len(reported) == 0
}

func tadReading(output string) (*tracking.TADReading, string) {
	exit, size, ok := qaReceiptExit(output)
	if !ok || exit != 0 || size > 2048 {
		return nil, "The tool did not return a complete bounded result with exit zero."
	}
	_, payload, _ := strings.Cut(output, "\n")
	var reading tracking.TADReading
	if json.Unmarshal([]byte(payload[:size]), &reading, json.RejectUnknownMembers(true)) != nil || !reading.Valid() {
		return nil, "The tool result did not identify the deployment, revision, environment, service and observed value."
	}
	return &reading, ""
}

// Claude can complete a valid native session with denied tools. Only the
// exact approved Bash uses may have per-check denials. A missing, reused,
// contradictory, or unapproved use cannot explain an aggregate failure.
func tadDeniedToolIDs(stream, adapter, workspace, revision string, checks []tracking.TADCheck) (map[string]bool, bool) {
	if adapter != "claude" {
		return nil, true
	}
	type denial struct {
		ID    string `json:"tool_use_id"`
		Tool  string `json:"tool_name"`
		Input struct {
			Command string `json:"command"`
		} `json:"tool_input"`
	}
	denied := make(map[string]bool)
	claimedCommands := make(map[string]string)
	uses := make(map[string]string)
	receipts := make(map[string]qaToolReceipt)
	for line := range strings.SplitSeq(stream, "\n") {
		var frame struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			denial
			Denials []denial `json:"permission_denials"`
		}
		// The harness has already validated global stream integrity. This
		// narrower decode verifies the denial metadata used by TAD.
		if line == "" {
			continue
		}
		if json.Unmarshal([]byte(line), &frame) != nil {
			return nil, false
		}
		readClaudeQAReceipt([]byte(line), uses, receipts)
		switch {
		case frame.Type == "result":
			for _, item := range frame.Denials {
				if item.ID == "" || item.Tool != "Bash" {
					return nil, false
				}
				if _, duplicate := claimedCommands[item.ID]; duplicate {
					return nil, false
				}
				claimedCommands[item.ID] = item.Input.Command
				denied[item.ID] = true
			}
		case frame.Type == "system" && frame.Subtype == "permission_denied":
			if frame.ID == "" || frame.Tool != "Bash" {
				return nil, false
			}
			denied[frame.ID] = true
		}
	}
	for id := range denied {
		command := uses[id]
		if declared := claimedCommands[id]; declared != "" && declared != command {
			return nil, false
		}
		if receipts[id].Output != "" || !slices.ContainsFunc(checks, func(check tracking.TADCheck) bool {
			return validQACommand(command, adapter, check.Command, workspace, revision)
		}) {
			return nil, false
		}
	}
	return denied, true
}
