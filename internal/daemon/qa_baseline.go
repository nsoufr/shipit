package daemon

import (
	"context"
	"errors"
	"log"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/github"
	"github.com/contribyard/shipit/internal/tracking"
)

type qaBaselineWorker struct {
	builder
}

type qaBaselineOffer struct {
	spec        tracking.QABaselineSpec
	invocation  harness.Invocation
	connection  buildConnection
	specialized qaSpecializedInputs
}

func (w qaBaselineWorker) loop(ctx context.Context) {
	ticks := time.NewTicker(time.Second)
	defer ticks.Stop()
	var attempts sync.WaitGroup
	defer attempts.Wait()
	for ctx.Err() == nil {
		if err := w.observePulls(ctx); err != nil && ctx.Err() == nil {
			log.Print("shipit: PR observation could not read or update local state")
		}
		if err := w.schedule(ctx, &attempts); err != nil && ctx.Err() == nil {
			log.Print("shipit: QA scheduling could not read or update local state")
		}
		if err := w.finalizeQA(ctx); err != nil && ctx.Err() == nil {
			log.Print("shipit: QA verdict or publication could not read or update local state")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticks.C:
		}
	}
}

func (w qaBaselineWorker) schedule(ctx context.Context, attempts *sync.WaitGroup) error {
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
					if err := local.NoticeQABaselinePrerequisite(owner.ID, "", "configuration",
						"Shipit cannot read the QA baseline configuration.", "Correct the daemon's Shipit configuration."); err != nil {
						return err
					}
				}
				continue
			}
			if err := local.ConfirmQABaselinePrerequisite(owner.ID, "", "configuration"); err != nil {
				return err
			}
			selection, _ := settings.Project(owner.ID)
			if local.EffectiveTrackingBackend(owner.ID, selection.Backend) == "" {
				continue
			}
			reservations := local.Reservations(settings)
			var offer qaBaselineOffer
			claim, ok, err := reservations.SelectQAProcedures(owner.ID, w.proofs, func(task tracking.Task, kind tracking.QASpecializedKind) error {
				var unmet buildPrerequisite
				var err error
				role := "qa"
				if kind != "" {
					role = "qa_" + string(kind)
				} else if task.Status == tracking.StatusRunning {
					role = "qa_correctness"
				}
				offer, err = w.prepareProcedure(ctx, settings, selection.Roles[role], task, kind)
				if errors.As(err, &unmet) {
					if noticeErr := local.NoticeQABaselinePrerequisite(task.ProjectID, task.ID, unmet.reason, unmet.message, unmet.action); noticeErr != nil {
						return noticeErr
					}
					if errors.Is(err, tracking.ErrQATaskPrerequisite) {
						return tracking.ErrQATaskPrerequisite
					}
					return tracking.ErrConflict
				}
				return err
			})
			if ok {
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

func qaPullNumber(link tracking.PRRevision, repo scm.Repository) (int, bool) {
	suffix, ok := strings.CutPrefix(link.Identity, repo.Owner+"/"+repo.Name+"#")
	number, err := strconv.Atoi(suffix)
	return number, ok && err == nil && number > 0 && strconv.Itoa(number) == suffix &&
		len(link.Revision) == 40 && tracking.ValidResourceCommit(link.Revision)
}

func observeQASubject(ctx context.Context, upstream *github.Publisher, pull scm.PullRequest) (tracking.QAPullSubject, error) {
	seen, err := upstream.OpenPull(ctx, pull)
	if err != nil {
		return tracking.QAPullSubject{}, err
	}
	return qaPullSubject(seen), nil
}

func qaPullSubject(seen scm.Observation) tracking.QAPullSubject {
	return tracking.QAPullSubject{Pull: seen.PullRequest, ID: seen.ID,
		Head: scm.PublicationRevision{Repository: *seen.Head.Repository, Branch: seen.Head.Ref, SHA: seen.Head.SHA},
		Base: scm.PublicationRevision{Repository: *seen.Base.Repository, Branch: seen.Base.Ref, SHA: seen.Base.SHA},
	}
}

func (w qaBaselineWorker) prepare(ctx context.Context, settings config.Config, route config.Route, task tracking.Task) (qaBaselineOffer, error) {
	return w.prepareProcedure(ctx, settings, route, task, "")
}

func (w qaBaselineWorker) prepareProcedure(ctx context.Context, settings config.Config, route config.Route, task tracking.Task, kind tracking.QASpecializedKind) (qaBaselineOffer, error) {
	correctness := task.Status == tracking.StatusRunning && kind == ""
	if kind != "" && route.Harness == "" {
		return qaBaselineOffer{}, specializedPrerequisite(kind, "route", "The required QA procedure has no configured harness.",
			"Set its explicit role in the project's overrides or global Shipit configuration.")
	}
	if correctness && route.Harness == "" {
		return qaBaselineOffer{}, errors.Join(tracking.ErrQATaskPrerequisite,
			buildPrerequisite{"correctness_route", "Independent QA requires a configured harness.",
				"Set roles.qa_correctness in this project's overrides or the global Shipit configuration."})
	}
	if route.Harness == "" {
		return qaBaselineOffer{}, buildPrerequisite{"route", "The repository QA baseline requires a configured harness.",
			"Set roles.qa in this project's overrides or the global Shipit configuration."}
	}
	binding, ok := settings.BuildBinding(task.ProjectID)
	if !ok {
		return qaBaselineOffer{}, buildPrerequisite{"scm", "QA has no trusted upstream GitHub repository binding.",
			"Set this project's build_scm repository and daemon credential reference."}
	}
	number, ok := qaPullNumber(task.PR, binding.Repository)
	if !ok {
		return qaBaselineOffer{}, errors.Join(tracking.ErrQATaskPrerequisite,
			buildPrerequisite{"subject", "The tracked PR identity or revision does not match the bound QA repository.",
				"Verify the upstream PR identity and record an exact full head SHA."})
	}
	local := w.runner.resources.local
	repository, err := local.GetProjectRepository(task.ProjectID)
	if err != nil || !(project.Identity{ID: task.ProjectID, CommonDir: repository.CommonDir}).VerifyCommonDir() {
		return qaBaselineOffer{}, buildPrerequisite{"source", "QA cannot open the registered repository.",
			"Restore access to the bound local repository or register it with shipit init."}
	}
	connection, err := w.connectBuild(binding)
	if err != nil {
		return qaBaselineOffer{}, buildPrerequisite{"credentials", "QA cannot access the configured GitHub credential.",
			"Supply the credential in the daemon's configured build_scm environment reference."}
	}
	latest, err := local.GetPRObservation(task.ProjectID, task.ID)
	if err != nil {
		return qaBaselineOffer{}, err
	}
	if latest.State != "" && latest.State != tracking.PRPending {
		return qaBaselineOffer{}, errors.Join(tracking.ErrQATaskPrerequisite,
			buildPrerequisite{"revision", "QA is waiting for a verified open observation of this PR and its review context.",
				"Check the upstream PR and daemon read access."})
	}
	pull := scm.PullRequest{Repository: binding.Repository, Number: number}
	subject, err := observeQASubject(ctx, connection.publisher, pull)
	if err != nil || subject.Head.SHA != task.PR.Revision {
		gap := buildPrerequisite{"revision", "QA could not confirm the tracked head of the open upstream PR.",
			"Check the upstream PR and daemon read access. Shipit observes changed heads on its next poll."}
		var observed *scm.Error
		// A missing pull after successful authentication and repository verification
		// is specific to this task. Other provider failures may affect the project.
		if err == nil || errors.As(err, &observed) && observed.Kind == scm.Unavailable && observed.Operation == "pull request" {
			return qaBaselineOffer{}, errors.Join(gap, tracking.ErrQATaskPrerequisite)
		}
		return qaBaselineOffer{}, gap
	}
	if err := local.CheckPRObservation(task, subject); err != nil {
		if !errors.Is(err, tracking.ErrConflict) {
			return qaBaselineOffer{}, err
		}
		return qaBaselineOffer{}, errors.Join(tracking.ErrQATaskPrerequisite,
			buildPrerequisite{"revision", "QA is waiting for a verified open observation of this PR and its review context.",
				"Check the upstream PR and daemon read access."})
	}
	spec := tracking.QABaselineSpec{Route: route, Repository: repository, Subject: subject,
		Plan: task.Plan, Split: task.Split, DecisionVersion: task.DecisionVersion, PRHeadRevision: task.PRHeadRevision}
	var prompt string
	var specialized qaSpecializedInputs
	if kind != "" {
		spec, specialized, err = w.specializedInputs(ctx, task, spec, kind, connection.token)
		if err != nil {
			return qaBaselineOffer{}, err
		}
		prompt = specialized.prompt(kind)
	} else if correctness {
		baseline, err := local.LatestQABaseline(task.ProjectID, task.ID)
		if err != nil {
			return qaBaselineOffer{}, err
		}
		if baseline.Subject != spec.Subject || baseline.Repository != spec.Repository {
			return qaBaselineOffer{}, errors.Join(tracking.ErrQATaskPrerequisite,
				buildPrerequisite{"correctness_subject", "The current upstream pull subject could not be matched to the successful baseline.",
					"Review the baseline and upstream subject. For a confirmed base change at the same head, run shipit task decision retry-qa with the current task revision, plan and PR."})
		}
		spec.BaselineRun, spec.BaselineReport = baseline.RunID, baseline.Report
		prompt, err = w.correctnessPrompt(ctx, task, spec, connection.token)
		if err != nil {
			return qaBaselineOffer{}, errors.Join(tracking.ErrQATaskPrerequisite,
				buildPrerequisite{"correctness_requirements", "Independent QA cannot verify the pinned baseline or requirements.",
					"Inspect the retained baseline artifact and the task and parent requirements."})
		}
	} else {
		prompt, err = w.qaPrompt(ctx, task, spec, connection.token)
	}
	if err != nil {
		return qaBaselineOffer{}, buildPrerequisite{"requirements", "QA could not read the exact applicable requirements within the prompt limit.",
			"Check the recorded task, released plan and parent plan references."}
	}
	invocation, err := w.buildInvocation(ctx, route, prompt, connection.token)
	if err != nil {
		if kind != "" {
			return qaBaselineOffer{}, specializedPrerequisite(kind, "provider", "The configured specialized QA harness or exact model route is unavailable.",
				"Check the configured route and the native CLI executable and permissions available to the daemon.")
		}
		if correctness {
			return qaBaselineOffer{}, errors.Join(tracking.ErrQATaskPrerequisite,
				buildPrerequisite{"correctness_provider", "The configured independent QA harness or exact model route is unavailable.",
					"Check roles.qa_correctness and the native CLI executable and permissions available to the daemon."})
		}
		return qaBaselineOffer{}, buildPrerequisite{"provider", "The configured QA harness or exact model route is unavailable.",
			"Check roles.qa and the native CLI executable and permissions available to the daemon."}
	}
	for _, reason := range []string{"route", "scm", "subject", "source", "credentials", "revision", "requirements", "provider"} {
		if err := local.ConfirmQABaselinePrerequisite(task.ProjectID, task.ID, reason); err != nil {
			return qaBaselineOffer{}, err
		}
	}
	if correctness {
		for _, reason := range []string{"correctness_route", "correctness_provider", "correctness_subject", "correctness_requirements"} {
			if err := local.ConfirmQABaselinePrerequisite(task.ProjectID, task.ID, reason); err != nil {
				return qaBaselineOffer{}, err
			}
		}
	}
	if kind != "" {
		for _, reason := range []string{"route", "provider", "subject", "evidence", "requirements"} {
			if err := local.ConfirmQABaselinePrerequisite(task.ProjectID, task.ID, "qa_"+string(kind)+"_"+reason); err != nil {
				return qaBaselineOffer{}, err
			}
		}
	}
	return qaBaselineOffer{spec: spec, invocation: invocation, connection: connection, specialized: specialized}, nil
}

func (w qaBaselineWorker) start(ctx context.Context, attempts *sync.WaitGroup, reservations *tracking.Reservations,
	claim tracking.Reservation, offer qaBaselineOffer) error {
	local := w.runner.resources.local
	run, err := local.BindQABaseline(claim, offer.spec)
	if err != nil {
		_, releaseErr := reservations.Release(claim.ProjectID, claim.ID, claim.Revision, "Shipit QA")
		return errors.Join(err, releaseErr)
	}
	attempts.Go(func() {
		if err := w.execute(ctx, run, offer); err != nil && ctx.Err() == nil {
			log.Printf("shipit: QA run %s needs reconciliation", run.ID)
		}
	})
	return nil
}

func (w qaBaselineWorker) execute(ctx context.Context, run tracking.Run, offer qaBaselineOffer) error {
	resources := w.runner.resources
	spec := offer.spec
	prepCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	git, err := openOwnedRemoteGit(prepCtx, resources.dataDir, w.cfg.BuildTransport, spec.Repository.CommonDir,
		spec.Subject.Pull.Repository, offer.connection.token)
	if err != nil {
		return w.prelaunch(ctx, run, false, "Shipit could not prepare the bound Git repository for QA.")
	}
	defer git.close()
	if err := git.fetchQASubject(prepCtx, spec.Subject); err != nil {
		return w.prelaunch(ctx, run, false, "Shipit could not fetch and verify the exact head and base from the upstream PR.")
	}
	identity := project.Identity{ID: run.ProjectID, CommonDir: spec.Repository.CommonDir}
	bundle, err := resources.acquireSource(prepCtx, identity, run.ID, spec.Subject.Head.SHA, nil)
	if err != nil {
		return w.prelaunch(ctx, run, false, "Shipit could not create a fresh checkout of the recorded PR head.")
	}
	confirmed, err := observeQASubject(prepCtx, offer.connection.publisher, spec.Subject.Pull)
	if err != nil || confirmed != spec.Subject {
		return w.prelaunch(ctx, run, false, "The upstream PR changed or became unverifiable before QA launch.")
	}
	var change qaChangeBasis
	if run.QASpecialized != "" {
		input, err := w.reverifySpecializedInputs(prepCtx, run, offer)
		if err != nil {
			return w.prelaunch(ctx, run, false, "The pinned reports or requirements could not be reverified before specialized QA launch.")
		}
		if run.QASpecialized == tracking.QAApplicability {
			change = git.qaChangeBasis(prepCtx, spec.Subject)
			input.Change = &change
		}
		offer.specialized = input
		offer.invocation.Stdin = input.prompt(run.QASpecialized)
	} else if run.QACorrectness {
		if _, err := qaCorrectnessBaseline(prepCtx, w.runner.artifacts, run.ProjectID, run.TaskID, spec); err != nil {
			return w.prelaunch(ctx, run, false, "The pinned baseline evidence could not be verified before independent QA launch.")
		}
	}
	prompt := offer.invocation.Stdin
	offer.invocation.Stdin += "Canonical native check wrapper for this workspace:\n" + qaWrappedCommand("make check", bundle.Worktree, spec.Subject.Head.SHA) + "\n"
	if prompt == "" || !offer.invocation.Valid() || strings.Contains(offer.invocation.Stdin, offer.connection.token) {
		return w.prelaunch(ctx, run, false, "The assigned QA workspace could not be included in the bounded native input.")
	}
	execution, err := w.runner.Execute(ctx, run.ProjectID, run.ID, run.Revision, offer.invocation, w.proofs)
	if err != nil {
		current, readErr := resources.local.GetRun(run.ProjectID, run.ID)
		if readErr != nil {
			return readErr
		}
		if current.State == tracking.RunPrepared {
			return w.prelaunch(ctx, current, errors.Is(err, tracking.ErrConflict), "Shipit could not launch the assigned QA stage.")
		}
		execution, err = w.runner.Get(run.ProjectID, run.ID)
		if err != nil {
			return err
		}
	}
	run.HarnessAdapter = execution.Adapter
	local := resources.local
	result := tracking.QABaselineResult{Outcome: tracking.QABaselineIncomplete, Message: "The QA stage did not obtain a verified native result."}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if !execution.CapacityReleased || execution.Completion.Outcome != tracking.HarnessSucceeded {
		return local.FinishQABaseline(run.ProjectID, run.ID, result)
	}
	if run.QASpecialized != "" {
		result, err = w.collectSpecialized(ctx, run, offer, bundle, execution, git, change)
	} else if run.QACorrectness {
		result, err = w.collectCorrectness(ctx, run, spec, bundle, execution, git, offer.connection)
	} else {
		result, err = w.collect(ctx, run, spec, bundle, execution, git, offer.connection)
	}
	if err != nil {
		return err
	}
	return local.FinishQABaseline(run.ProjectID, run.ID, result)
}

func (w qaBaselineWorker) prelaunch(ctx context.Context, run tracking.Run, contended bool, message string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	local := w.runner.resources.local
	control, err := local.GetProjectExecution(run.ProjectID)
	if err != nil {
		return err
	}
	outcome := tracking.QABaselineIncomplete
	if control.State == tracking.ExecutionPaused || contended {
		outcome = tracking.QABaselineDeferred
	}
	return local.FinishQABaseline(run.ProjectID, run.ID, tracking.QABaselineResult{Outcome: outcome, Message: message})
}

func (w qaBaselineWorker) reconcile(ctx context.Context) error {
	local := w.runner.resources.local
	for _, list := range []func(tracking.PageRequest) (tracking.Page[tracking.QABaseline], error){local.ListQABaselines, local.ListQACorrectness} {
		if err := w.reconcileQAStage(ctx, list); err != nil {
			return err
		}
	}
	for _, kind := range []tracking.QASpecializedKind{tracking.QAApplicability, tracking.QAUIPlan, tracking.QAUIExecute, tracking.QAAPI, tracking.QABackground} {
		if err := w.reconcileQAStage(ctx, func(page tracking.PageRequest) (tracking.Page[tracking.QABaseline], error) {
			return local.ListQASpecialized(kind, page)
		}); err != nil {
			return err
		}
	}
	return nil
}

func (w qaBaselineWorker) reconcileQAStage(ctx context.Context, list func(tracking.PageRequest) (tracking.Page[tracking.QABaseline], error)) error {
	for cursor := ""; ctx.Err() == nil; {
		page, err := list(tracking.PageRequest{Cursor: cursor})
		if err != nil {
			return err
		}
		for _, row := range page.Items {
			if row.Outcome == "" {
				if err := w.reconcileBaseline(ctx, row); err != nil {
					return err
				}
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		cursor = page.NextCursor
	}
	return ctx.Err()
}
