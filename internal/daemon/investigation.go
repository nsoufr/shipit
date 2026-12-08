package daemon

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	investigationRole     = "investigate"
	investigationTick     = 250 * time.Millisecond
	investigationTimeout  = 15 * time.Minute
	investigationRecovery = "Review the run and evidence. Use shipit task decision return-to-shaping at the current task revision to request another investigation, or record a Stop decision."
)

type investigator struct {
	cfg    Config
	runner *Runner
	proofs tracking.DependencyProofReader
}

func (w investigator) loop(ctx context.Context) {
	ticks := time.NewTicker(investigationTick)
	defer ticks.Stop()
	var attempts sync.WaitGroup
	defer attempts.Wait()
	for ctx.Err() == nil {
		if err := w.schedule(ctx, &attempts); err != nil && ctx.Err() == nil {
			log.Print("shipit: investigation scheduling could not read or update local state")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
	}
}

func (w investigator) schedule(ctx context.Context, attempts *sync.WaitGroup) error {
	local := w.runner.resources.local
	settings, configErr := config.Load(w.cfg.ConfigFile)
	for request := (tracking.PageRequest{}); ctx.Err() == nil; {
		page, err := local.ListProjects(request)
		if err != nil {
			return err
		}
		for _, p := range page.Items {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			control, err := local.GetProjectExecution(p.ID)
			if err != nil {
				return err
			}
			if control.State != tracking.ExecutionEnabled {
				continue
			}
			selection, _ := settings.Project(p.ID)
			if configErr != nil {
				err = local.NoticeInvestigationPrerequisite(p.ID, "configuration", "Shipit cannot read a valid configuration for preliminary investigation.",
					"Correct the daemon's Shipit configuration. Enabled local projects will be reconsidered when the configuration can be read.")
			} else {
				err = local.ConfirmInvestigationPrerequisite(p.ID, "configuration")
				if err == nil && local.EffectiveTrackingBackend(p.ID, selection.Backend) != "" {
					err = w.offer(ctx, attempts, settings, p.ID, selection.Roles[investigationRole])
				}
			}
			if err != nil && !errors.Is(err, tracking.ErrConflict) && !errors.Is(err, tracking.ErrReservationCapacity) {
				return err
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		request.Cursor = page.NextCursor
	}
	return ctx.Err()
}

type investigationOffer struct {
	identity   project.Identity
	spec       tracking.InvestigationSpec
	invocation harness.Invocation
}

type investigationPrerequisite struct {
	reason, message, action string
}

func (p investigationPrerequisite) Error() string { return p.message }

func (w investigator) offer(ctx context.Context, attempts *sync.WaitGroup, settings config.Config, owner project.ID, route config.Route) error {
	local := w.runner.resources.local
	reservations := local.Reservations(settings)
	var offer investigationOffer
	claim, ok, err := reservations.SelectInvestigation(owner, w.proofs, func(task tracking.Task) error {
		var err error
		offer, err = w.prepare(ctx, task, route)
		return err
	})
	var prerequisite investigationPrerequisite
	if errors.As(err, &prerequisite) {
		return local.NoticeInvestigationPrerequisite(owner, prerequisite.reason, prerequisite.message, prerequisite.action)
	}
	if !ok {
		return err
	}
	run, err := local.BindInvestigation(claim, offer.spec)
	if err != nil {
		// Binding cannot start a process. Only release this exact reservation.
		_, releaseErr := reservations.Release(owner, claim.ID, claim.Revision, "Shipit investigation")
		return errors.Join(err, releaseErr)
	}
	attempts.Go(func() {
		if err := w.execute(ctx, run, offer); err != nil && ctx.Err() == nil {
			log.Printf("shipit: investigation %s needs reconciliation", run.ID)
		}
	})
	return nil
}

func (w investigator) prepare(ctx context.Context, task tracking.Task, route config.Route) (investigationOffer, error) {
	if route.Harness == "" {
		return investigationOffer{}, investigationPrerequisite{"route", "Preliminary investigation requires a configured harness.",
			"Set roles.investigate to a supported harness in the project or global Shipit configuration."}
	}
	local := w.runner.resources.local
	if err := local.ConfirmInvestigationPrerequisite(task.ProjectID, "route"); err != nil {
		return investigationOffer{}, err
	}
	identity, commit, err := w.repository(ctx, task.ProjectID)
	if err != nil {
		return investigationOffer{}, err
	}
	if err := local.ConfirmInvestigationPrerequisite(task.ProjectID, "repository"); err != nil {
		return investigationOffer{}, err
	}
	prompt := investigationPrompt(task, commit)
	invocation, err := w.invocation(ctx, route, prompt)
	if err == nil {
		// NativeCommand performs bounded version/help discovery and only
		// constructs a command. No native process or session is started.
		_, err = harness.NativeCommand(ctx, invocation.Adapter, invocation.Executable,
			"00000000-0000-0000-0000-000000000000", w.runner.resources.dataDir, "dumb")
	}
	if err != nil {
		if ctx.Err() != nil {
			return investigationOffer{}, ctx.Err()
		}
		return investigationOffer{}, investigationPrerequisite{"provider", "The configured investigation route is unavailable or cannot start and resume a supported native session.",
			"Check roles.investigate and the harness executable in the daemon's PATH. Check support for batch execution and native resume."}
	}
	if err := local.ConfirmInvestigationPrerequisite(task.ProjectID, "provider"); err != nil {
		return investigationOffer{}, err
	}
	return investigationOffer{identity, tracking.InvestigationSpec{Route: route, CommonDir: identity.CommonDir, Commit: commit}, invocation}, nil
}

func (w investigator) repository(ctx context.Context, owner project.ID) (project.Identity, string, error) {
	repository, err := w.runner.resources.local.GetProjectRepository(owner)
	if err != nil && !errors.Is(err, tracking.ErrNotFound) {
		return project.Identity{}, "", err
	}
	identity := project.Identity{ID: owner, CommonDir: repository.CommonDir}
	if identity.VerifyCommonDir() {
		gitCtx, cancel := context.WithTimeout(ctx, ioTimeout)
		defer cancel()
		object, err := (resourceGit{commonDir: identity.CommonDir}).run(gitCtx, "", "rev-parse", "--verify", "--end-of-options", "HEAD^{commit}")
		revision, terminated := strings.CutSuffix(string(object), "\n")
		if err == nil && terminated && tracking.ValidResourceCommit(revision) {
			return identity, revision, nil
		}
	}
	return project.Identity{}, "", investigationPrerequisite{"repository", "The canonical repository source or its HEAD commit is unavailable for preliminary investigation.",
		"Run shipit init from the intended checkout to record its repository binding, or restore access to the bound repository and its HEAD."}
}

func (w investigator) invocation(ctx context.Context, route config.Route, prompt string) (harness.Invocation, error) {
	if route.Harness == config.Codex {
		adapter, err := harness.DiscoverCodex(ctx, w.cfg.nativeCodexPath)
		if err != nil {
			return harness.Invocation{}, err
		}
		return adapter.Invocation(harness.CodexRequest{Model: route.Model, Access: harness.CodexReadOnly, Prompt: prompt, Timeout: investigationTimeout})
	}
	adapter, err := harness.DiscoverClaude(ctx, w.cfg.nativeClaudePath)
	if err != nil {
		return harness.Invocation{}, err
	}
	return adapter.Invocation(harness.ClaudeRequest{Model: route.Model, Permission: harness.ClaudeDontAsk, ReadOnly: true, Prompt: prompt, Timeout: investigationTimeout})
}

func (w investigator) execute(ctx context.Context, run tracking.Run, offer investigationOffer) error {
	resources := w.runner.resources
	local := resources.local
	prepareCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	_, err := resources.acquireSource(prepareCtx, offer.identity, run.ID, offer.spec.Commit, nil)
	cancel()
	if err != nil {
		return w.beforeLaunch(ctx, run, false, "Shipit could not prepare the pinned investigation workspace.")
	}
	execution, err := w.runner.Execute(ctx, run.ProjectID, run.ID, run.Revision, offer.invocation, w.proofs)
	if err != nil {
		current, readErr := local.GetRun(run.ProjectID, run.ID)
		if readErr != nil {
			return readErr
		}
		if current.State == tracking.RunPrepared {
			return w.beforeLaunch(ctx, run, errors.Is(err, tracking.ErrConflict), "Shipit could not start the preliminary investigation.")
		}
		// A lost completion reply may already have committed a stop receipt.
		execution, err = w.runner.Get(run.ProjectID, run.ID)
		if err != nil {
			return err
		}
	}
	run.HarnessAdapter = execution.Adapter
	return w.publish(ctx, run, offer.spec, execution)
}

func (w investigator) beforeLaunch(ctx context.Context, run tracking.Run, contended bool, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	local := w.runner.resources.local
	control, err := local.GetProjectExecution(run.ProjectID)
	if err != nil {
		return err
	}
	if control.State == tracking.ExecutionPaused || contended {
		return local.FinishInvestigation(run.ProjectID, run.ID, tracking.InvestigationResult{Outcome: tracking.InvestigationDeferred})
	}
	return local.FinishInvestigation(run.ProjectID, run.ID, investigationFailure(message))
}

func investigationFailure(message string) tracking.InvestigationResult {
	return tracking.InvestigationResult{
		Outcome: tracking.InvestigationFailed, Message: message, Action: investigationRecovery,
	}
}

func (w investigator) publish(ctx context.Context, run tracking.Run, spec tracking.InvestigationSpec, execution tracking.HarnessExecution) error {
	resources := w.runner.resources
	result := tracking.InvestigationResult{
		Outcome: tracking.InvestigationInterrupted,
		Message: "Shipit cannot confirm that the investigation process stopped. The capacity claim and owned workspace are held.",
		Action:  "Inspect the exact run and its process before deciding how to proceed. A held claim prevents another launch.",
	}
	if execution.CapacityReleased {
		result = w.stopped(ctx, run, spec, *execution.Completion)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return resources.local.FinishInvestigation(run.ProjectID, run.ID, result)
}

func (w investigator) stopped(ctx context.Context, run tracking.Run, spec tracking.InvestigationSpec, completion tracking.HarnessCompletion) tracking.InvestigationResult {
	result := investigationFailure(fmt.Sprintf("The preliminary investigation ended with outcome %s.", completion.Outcome))
	result.Evidence = investigationOutputRefs(completion)
	if completion.Outcome != tracking.HarnessSucceeded {
		return result
	}
	continuation := completion.Result.Continuation
	if harness.NativeSessionID(continuation.SessionID) == "" || continuation.Context != "" {
		result.Message = "The investigation ended without a verified native continuation."
		return result
	}
	bundle, err := w.runner.resources.Reconcile(ctx, run.ProjectID, run.ID)
	if err != nil || bundle.State != tracking.ResourcesReady {
		result.Message = "The original investigation workspace is unavailable for native continuation."
		return result
	}
	body, err := w.readInvestigationEvidence(ctx, run, spec, bundle.Worktree, completion)
	if err != nil {
		result.Message = "The preliminary investigation output does not contain complete, valid evidence for this run."
		return result
	}
	evidence, err := w.runner.artifacts.WriteInvestigationEvidence(run, body)
	if err != nil {
		result.Message = "The preliminary investigation evidence could not be recorded."
		return result
	}
	result.Evidence = append([]tracking.InboxArtifactRef{{ID: evidence.ID, Version: evidence.Version}}, result.Evidence...)
	result.Outcome = tracking.InvestigationHandoff
	result.Message = "Preliminary investigation is ready for human-led shaping. Review the observations, hypotheses, verification gaps and open questions in the evidence."
	return result
}

func investigationOutputRefs(completion tracking.HarnessCompletion) []tracking.InboxArtifactRef {
	var artifacts []tracking.InboxArtifactRef
	for _, output := range []tracking.HarnessOutput{completion.Stdout, completion.Stderr} {
		if output.Artifact != nil {
			artifacts = append(artifacts, tracking.InboxArtifactRef{ID: output.Artifact.ID, Version: output.Artifact.Version})
		}
	}
	return artifacts
}

func (w investigator) reconcile(ctx context.Context) error {
	local := w.runner.resources.local
	if err := local.CheckInvestigationRunPurposes(ctx); err != nil {
		return err
	}
	for request := (tracking.PageRequest{}); ctx.Err() == nil; {
		page, err := local.ListInvestigations(request)
		if err != nil {
			return err
		}
		for _, investigation := range page.Items {
			if investigation.Outcome == tracking.InvestigationHandoff {
				if err := local.CheckInvestigationHandoff(investigation.ProjectID, investigation.RunID); err != nil {
					return err
				}
				continue
			}
			if investigation.Outcome != "" {
				continue
			}
			run, err := local.GetRun(investigation.ProjectID, investigation.RunID)
			if err != nil {
				return err
			}
			if run.State == tracking.RunPrepared {
				err := local.FinishInvestigation(run.ProjectID, run.ID, investigationFailure("Shipit stopped before an investigation launch was authorized."))
				if err != nil {
					return err
				}
				continue
			}
			execution, err := w.runner.Get(run.ProjectID, run.ID)
			if err != nil {
				return err
			}
			if err := w.publish(ctx, run, investigation.InvestigationSpec, execution); err != nil {
				return err
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		request.Cursor = page.NextCursor
	}
	return ctx.Err()
}
