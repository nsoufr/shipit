package daemon

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"log"
	"os"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/github"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const buildTimeout = 30 * time.Minute

type builder struct {
	cfg    Config
	runner *Runner
	db     *store.Store
	proofs tracking.DependencyProofReader
}

type buildPrerequisite struct {
	reason, message, action string
}

func (p buildPrerequisite) Error() string { return p.message }

type buildOffer struct {
	spec       tracking.BuildSpec
	invocation harness.Invocation
	connection buildConnection
}

type buildConnection struct {
	publisher *github.Publisher
	token     string
}

func (w builder) loop(ctx context.Context) {
	ticks := time.NewTicker(time.Second)
	defer ticks.Stop()
	var attempts sync.WaitGroup
	defer attempts.Wait()
	for ctx.Err() == nil {
		if err := w.schedule(ctx, &attempts); err != nil && ctx.Err() == nil {
			log.Print("shipit: Build scheduling could not read or update local state")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
	}
}

func (w builder) schedule(ctx context.Context, attempts *sync.WaitGroup) error {
	local := w.runner.resources.local
	settings, configErr := config.Load(w.cfg.ConfigFile)
	for cursor := ""; ctx.Err() == nil; {
		page, err := local.ListProjects(tracking.PageRequest{Cursor: cursor})
		if err != nil {
			return err
		}
		for _, owner := range page.Items {
			if configErr != nil {
				control, err := local.GetProjectExecution(owner.ID)
				if err != nil {
					return err
				}
				if control.State == tracking.ExecutionEnabled {
					if err := local.NoticeBuildPrerequisite(owner.ID, "configuration", "Shipit cannot read the configuration for Build.",
						"Correct the daemon's Shipit configuration."); err != nil {
						return err
					}
				}
				continue
			}
			selection, _ := settings.Project(owner.ID)
			if local.EffectiveTrackingBackend(owner.ID, selection.Backend) == "" {
				continue
			}
			reservations := local.Reservations(settings)
			var offer buildOffer
			claim, ok, err := reservations.SelectBuild(owner.ID, w.proofs, func(task tracking.Task) error {
				offer, err = w.prepare(ctx, settings, selection.Roles["build"], task)
				return err
			})
			var unmet buildPrerequisite
			switch {
			case errors.As(err, &unmet):
				err = local.NoticeBuildPrerequisite(owner.ID, unmet.reason, unmet.message, unmet.action)
			case ok:
				err = w.start(ctx, attempts, reservations, claim, offer)
			}
			if err != nil && !errors.Is(err, tracking.ErrConflict) && !errors.Is(err, tracking.ErrReservationCapacity) {
				return err
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		cursor = page.NextCursor
	}
	return ctx.Err()
}

func (w builder) prepare(ctx context.Context, settings config.Config, route config.Route, task tracking.Task) (buildOffer, error) {
	if route.Harness == "" {
		return buildOffer{}, buildPrerequisite{"route", "Released Build requires a configured harness.",
			"Set roles.build in this project's overrides or in the global Shipit configuration."}
	}
	binding, ok := settings.BuildBinding(task.ProjectID)
	if !ok {
		return buildOffer{}, buildPrerequisite{"scm", "Released Build has no trusted GitHub repository binding.",
			"Configure this project's build_scm repository, base branch, expected GitHub user ID and token environment reference."}
	}
	local := w.runner.resources.local
	decision, err := local.GetTaskDecision(task.ProjectID, task.ID, task.BuildDecisionVersion)
	if err != nil {
		return buildOffer{}, err
	}
	if decision.Handoff == nil {
		return buildOffer{}, buildPrerequisite{"source", "Released Build has no pinned repository source.",
			"Return the task to shaping and release the exact plan, source commit, and graph revision."}
	}
	handoff := decision.Handoff
	repository := handoff.Repository
	identity := project.Identity{ID: task.ProjectID, CommonDir: repository.CommonDir}
	git := resourceGit{commonDir: repository.CommonDir}
	verifyCtx, cancel := context.WithTimeout(ctx, ioTimeout)
	defer cancel()
	if len(handoff.SourceCommit) != 40 || !identity.VerifyCommonDir() || git.verifyCommit(verifyCtx, handoff.SourceCommit) != nil {
		return buildOffer{}, buildPrerequisite{"source", "Released Build cannot read the pinned repository commit.",
			"Restore access to the bound repository and its exact released commit."}
	}
	prior, err := local.BuildPrior(task, binding)
	if errors.Is(err, tracking.ErrConflict) {
		return buildOffer{}, buildPrerequisite{"prior", "Shipit cannot attribute this task's existing PR or an earlier publication attempt.",
			"Review the previous Build run, exact remote branch and draft identity before authorizing more work."}
	}
	if err != nil {
		return buildOffer{}, err
	}
	connection, err := w.connectBuild(binding)
	if err != nil {
		return buildOffer{}, err
	}
	base, err := connection.publisher.BuildBase(ctx, binding.Repository, binding.BaseBranch)
	if err != nil {
		return buildOffer{}, buildPrerequisite{"credentials", "Shipit could not verify the GitHub author, repository, and base branch.",
			"Check the build_scm identity and supply a GitHub user token with access to the bound repository."}
	}
	spec := tracking.BuildSpec{Route: route, Repository: repository, Source: handoff.SourceCommit,
		GraphRevision: handoff.GraphRevision, Split: task.Split, SCM: binding, BaseSHA: base, Prior: prior}
	prompt, err := w.buildPrompt(ctx, task, spec, connection.token)
	if err != nil {
		return buildOffer{}, buildPrerequisite{"plan", "Shipit could not read the exact released plan within the Build input limit.",
			"Check the pinned task and parent artifacts. If their contents must change, return to shaping and release again."}
	}
	invocation, err := w.buildInvocation(ctx, route, prompt, connection.token)
	if err != nil {
		return buildOffer{}, buildPrerequisite{"provider", "The configured Build harness or model route is unavailable.",
			"Check roles.build and the native CLI executable and permissions available to the daemon."}
	}
	for _, reason := range []string{"configuration", "route", "scm", "source", "prior", "credentials", "plan", "provider"} {
		if err := local.ConfirmBuildPrerequisite(task.ProjectID, reason); err != nil {
			return buildOffer{}, err
		}
	}
	return buildOffer{spec: spec, invocation: invocation, connection: connection}, nil
}

func (w builder) connectBuild(binding config.BuildSCM) (buildConnection, error) {
	token := os.Getenv(binding.TokenEnv)
	if token == "" {
		return buildConnection{}, buildPrerequisite{"credentials", "Released Build has no GitHub user credential.",
			"Supply the token to the daemon using the environment reference in this project's build_scm setting."}
	}
	publisher, err := w.buildPublisher(binding, token)
	if err != nil {
		return buildConnection{}, err
	}
	return buildConnection{publisher, token}, nil
}

func (w builder) buildPublisher(binding config.BuildSCM, token string) (*github.Publisher, error) {
	endpoint := w.cfg.BuildTransport.API
	if endpoint == "" {
		endpoint = "https://api.github.com"
	}
	return github.NewPublisher(endpoint, binding.AuthorID, func() string { return token })
}

func (w builder) buildInvocation(ctx context.Context, route config.Route, prompt, token string) (harness.Invocation, error) {
	secrets := []string{token}
	if route.Harness == config.Codex {
		adapter, err := harness.DiscoverCodex(ctx, w.cfg.nativeCodexPath)
		if err != nil {
			return harness.Invocation{}, err
		}
		return adapter.Invocation(harness.CodexRequest{Model: route.Model, Access: harness.CodexWorkspaceWrite,
			Prompt: prompt, Timeout: buildTimeout, SensitiveValues: secrets})
	}
	adapter, err := harness.DiscoverClaude(ctx, w.cfg.nativeClaudePath)
	if err != nil {
		return harness.Invocation{}, err
	}
	return adapter.Invocation(harness.ClaudeRequest{Model: route.Model, Permission: harness.ClaudeAcceptEdits,
		Prompt: prompt, Timeout: buildTimeout, SensitiveValues: secrets})
}

func (w builder) start(ctx context.Context, attempts *sync.WaitGroup, reservations *tracking.Reservations,
	claim tracking.Reservation, offer buildOffer) error {
	local := w.runner.resources.local
	run, err := local.BindBuild(claim, offer.spec)
	if err != nil {
		_, releaseErr := reservations.Release(claim.ProjectID, claim.ID, claim.Revision, "Shipit Build")
		return errors.Join(err, releaseErr)
	}
	attempts.Go(func() {
		if err := w.execute(ctx, run, offer); err != nil && ctx.Err() == nil {
			log.Printf("shipit: Build %s needs reconciliation", run.ID)
		}
	})
	return nil
}

func (w builder) execute(ctx context.Context, run tracking.Run, offer buildOffer) error {
	resources := w.runner.resources
	spec := offer.spec
	local := resources.local
	row, err := local.GetBuild(run.ProjectID, run.ID)
	if err != nil {
		return err
	}
	git, err := openBuildGit(ctx, resources.dataDir, w.cfg.BuildTransport, spec, offer.connection.token)
	if err != nil {
		return w.beforeBuildLaunch(ctx, run, false, "Shipit could not prepare the owned Git staging repository.")
	}
	defer git.close()
	if err := w.checkBuildRemote(ctx, git, row, offer.connection); err != nil {
		return w.beforeBuildLaunch(ctx, run, false, "The configured remote or previously approved draft no longer matches the Build subject.")
	}
	identity := project.Identity{ID: run.ProjectID, CommonDir: spec.Repository.CommonDir}
	prepareCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	bundle, err := resources.acquireSource(prepareCtx, identity, run.ID, spec.Source, nil)
	cancel()
	if err != nil {
		return w.beforeBuildLaunch(ctx, run, false, "Shipit could not prepare the exact released worktree.")
	}
	execution, err := w.runner.Execute(ctx, run.ProjectID, run.ID, run.Revision, offer.invocation, w.proofs)
	if err != nil {
		current, readErr := local.GetRun(run.ProjectID, run.ID)
		if readErr != nil {
			return readErr
		}
		if current.State == tracking.RunPrepared {
			return w.beforeBuildLaunch(ctx, current, errors.Is(err, tracking.ErrConflict), "Shipit could not launch the released Build.")
		}
		execution, err = w.runner.Get(run.ProjectID, run.ID)
		if err != nil {
			return err
		}
	}
	run.HarnessAdapter = execution.Adapter
	return w.processBuild(ctx, run, row, bundle, execution, git, offer.connection)
}

func (w builder) beforeBuildLaunch(ctx context.Context, run tracking.Run, contended bool, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	local := w.runner.resources.local
	control, err := local.GetProjectExecution(run.ProjectID)
	if err != nil {
		return err
	}
	outcome := tracking.BuildFailed
	if control.State == tracking.ExecutionPaused || contended {
		outcome = tracking.BuildDeferred
	}
	return local.FinishBuild(run.ProjectID, run.ID, tracking.BuildResult{Outcome: outcome, Message: message})
}

func (w builder) checkBuildRemote(ctx context.Context, git buildGit, row tracking.Build, upstream buildConnection) error {
	base, err := upstream.publisher.BuildBase(ctx, row.SCM.Repository, row.SCM.BaseBranch)
	if err != nil || base != row.BaseSHA {
		return errBuildGit
	}
	base, err = git.tip(ctx, row.SCM.BaseBranch)
	if err != nil || base != row.BaseSHA {
		return errBuildGit
	}
	head, err := git.tip(ctx, row.Branch)
	if err != nil || head != row.Prior.Head {
		return errBuildGit
	}
	if row.Prior == (tracking.BuildPull{}) {
		return nil
	}
	if err := verifyBuildPull(ctx, row, upstream, row.Prior); err != nil {
		return err
	}
	return git.fetchPrior(ctx, row.Prior)
}

func buildRevisions(row tracking.Build, head string) (scm.PublicationRevision, scm.PublicationRevision) {
	repo := row.SCM.Repository
	return scm.PublicationRevision{Repository: repo, Branch: row.Branch, SHA: head},
		scm.PublicationRevision{Repository: repo, Branch: row.SCM.BaseBranch, SHA: row.BaseSHA}
}

func verifyBuildPull(ctx context.Context, row tracking.Build, upstream buildConnection, pull tracking.BuildPull) error {
	head, base := buildRevisions(row, pull.Head)
	return upstream.publisher.VerifyBuildDraft(ctx, scm.PullRequest{Repository: row.SCM.Repository, Number: pull.Number}, pull.ID, head, base)
}

func (w builder) processBuild(ctx context.Context, run tracking.Run, row tracking.Build, bundle OwnedResources,
	execution tracking.HarnessExecution, git buildGit, upstream buildConnection) error {
	local := w.runner.resources.local
	result := tracking.BuildResult{Outcome: tracking.BuildFailed, Message: "Shipit did not obtain a verified Build result."}
	if execution.Completion != nil {
		result.Evidence = investigationOutputRefs(*execution.Completion)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !execution.CapacityReleased || execution.Completion.Outcome != tracking.HarnessSucceeded {
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	report, err := w.readBuildReport(ctx, run, row.Source, bundle.Worktree, *execution.Completion)
	if err != nil {
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	// The bounded strict JSON parser has validated all strings and integers.
	body, _ := json.Marshal(report)
	if bytes.Contains(body, []byte(upstream.token)) {
		result.Message = "The Build report contained a known credential. It was withheld."
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	artifact, err := w.runner.artifacts.WriteBuildEvidence(run, body)
	if err != nil {
		return err
	}
	ref := tracking.InboxArtifactRef{ID: artifact.ID, Version: artifact.Version}
	result.Evidence = append([]tracking.InboxArtifactRef{ref}, result.Evidence...)
	if report.Status != "success" {
		result.Message = "The Build harness reported failure. Its worktree and evidence are retained."
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	head, tree, err := w.buildTree(ctx, run, row, report, git, execution.FinishedAt)
	if err != nil {
		result.Message = "The owned worktree, reported paths, and exact Build commit could not be verified."
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	result.Message = "Shipit could not verify publication of the exact Build commit."
	row.Candidate = tracking.BuildCandidate{Head: head, Tree: tree, Report: ref}
	if err := w.checkBuildRemote(ctx, git, row, upstream); err != nil {
		return local.FinishBuild(run.ProjectID, run.ID, result)
	}
	if err := local.FenceBuildPush(run.ProjectID, run.ID, row.Candidate); err != nil {
		return w.buildFenceFailure(ctx, run, result, err)
	}
	_ = git.push(ctx, row)
	return w.finishBuildPublication(ctx, run, row, report, git, upstream, result, false)
}
