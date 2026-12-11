package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"syscall"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/service"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

const initHelp = `Usage: shipit [global options] init [--repo DIR] [--name NAME] [--backend local]
       [--role ROLE=HARNESS[:MODEL] ...] [--global-role ROLE=HARNESS[:MODEL] ...]
       [--skill-target codex|claude ...] [--skill-backup-dir DIR] [--replace-conflicts | --keep-conflicts]
       [--codex-executable PATH] [--claude-executable PATH]
       [--unit-dir DIR | --no-service]

Register the current Git repository and install project-level Codex and Claude skills.
Routes use codex or claude-code. An omitted model uses the harness default.
If no daemon is available, try to install and start the user service.
Use --no-service with a foreground daemon at the selected directories.
On a terminal without --json, init asks whether to replace or keep each
conflicting skill; see shipit skills sync --help.
`

var (
	initRepositoryPath = problem{"onboarding_repository_path", "Select Shipit and skill directories outside the repository and its Git metadata.", 1}
	initForeground     = problem{"unavailable", "Run shipit daemon in a separate terminal with the same directory settings, then rerun init.", 3}
	initSkillOptions   = problem{"onboarding_skill_options", "Check the skill targets, executable overrides and backup directory.", 2}
	initSkillsProblem  = problem{"onboarding_skills", "One or more requested skill installations need attention. Inspect the target results, then rerun init on a terminal to choose, or with --replace-conflicts or --keep-conflicts.", 1}
)

type initOptions struct {
	repo, name, backend, unitDir string
	noService                    bool
	settings                     config.ProjectChange
	skills                       skills.Options
}

type initDaemon struct {
	Status  string          `json:"status"`
	Install *service.Result `json:"install,omitempty"`
	Start   *service.Result `json:"start,omitempty"`
}

type initNextStep struct {
	Code    string           `json:"code"`
	Message string           `json:"message"`
	InboxID tracking.InboxID `json:"inbox_id,omitempty"`
}

type initResult struct {
	Version int    `json:"version"`
	Status  string `json:"status"`
	daemon.OnboardingReceipt
	Daemon    initDaemon            `json:"daemon"`
	Skills    []skills.TargetResult `json:"skills"`
	NextSteps []initNextStep        `json:"next_steps"`
}

func initCommand(ctx context.Context, global globalOptions, host serviceHost, args []string) (any, error) {
	opts, err := readInitOptions(args, global.json)
	if errors.Is(err, flag.ErrHelp) {
		return helpText(initHelp), nil
	}
	if err != nil {
		return nil, err
	}
	return opts.execute(ctx, global, host)
}

func readInitOptions(args []string, structured bool) (initOptions, error) {
	var opts initOptions
	f := newFlags()
	text := func(name string, target *string) {
		f.Func(name, "", f.once(name, func(value string) error {
			if value == "" {
				return argumentError
			}
			*target = value
			return nil
		}))
	}
	text("repo", &opts.repo)
	text("name", &opts.name)
	text("backend", &opts.backend)
	text("unit-dir", &opts.unitDir)
	f.boolean("no-service", &opts.noService)
	finish := skillFlags(f, &opts.skills, "skill-target")
	opts.settings.Roles = make(map[string]config.Route)
	opts.settings.GlobalRoles = make(map[string]config.Route)
	f.Func("role", "", initRoute(opts.settings.Roles))
	f.Func("global-role", "", initRoute(opts.settings.GlobalRoles))
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, err
		}
		return opts, argumentError
	}
	if f.NArg() != 0 || opts.noService && opts.unitDir != "" || finish(structured) != nil {
		return opts, argumentError
	}
	opts.settings.Backend = config.Backend(opts.backend)
	return opts, nil
}

func initRoute(routes map[string]config.Route) func(string) error {
	return func(value string) error {
		role, spec, found := strings.Cut(value, "=")
		harness, model, explicitModel := strings.Cut(spec, ":")
		if !found || role == "" || harness == "" || explicitModel && model == "" || routes[role].Harness != "" {
			return argumentError
		}
		routes[role] = config.Route{Harness: config.Harness(harness), Model: model}
		return nil
	}
}

func (opts initOptions) execute(ctx context.Context, global globalOptions, host serviceHost) (initResult, error) {
	result := initResult{Version: 1, Status: "incomplete", Daemon: initDaemon{Status: "not_attempted"},
		Skills: []skills.TargetResult{}, NextSteps: []initNextStep{}}
	worktree, err := project.DiscoverWorktree(ctx, opts.repo)
	if err != nil {
		return result, err
	}
	result.ProjectID = worktree.ID
	draft := tracking.ProjectDraft{Name: opts.name}
	if draft.Name == "" {
		draft.Name = worktree.Name()
	}
	if !draft.Valid() {
		return result, tracking.ErrInvalid
	}
	paths, runtimeDir, err := global.directories()
	if err != nil {
		return result, err
	}
	protected := worktree.ProtectedDirectories()
	if project.CheckWritePaths(protected, paths.ConfigFile, paths.DataDir, runtimeDir) != nil {
		return result, initRepositoryPath
	}
	if opts.skills.BackupDir == "" {
		opts.skills.BackupDir = paths.DataDir + "/skill-backups"
	}
	main, err := project.MainWorktree(ctx, worktree.Identity)
	if err != nil {
		return result, skillSourceProblem("The project's main worktree must be available before installing skills.")
	}
	opts.skills.ProtectedDirs = append(protected, main.Root)
	opts.skills.Project = &skills.ProjectInstall{Tree: main}
	if err := skills.ValidateOptions(opts.skills); err != nil {
		return result, initSkillOptionsProblem(err)
	}
	cfg, err := config.Load(paths.ConfigFile)
	if err == nil {
		err = cfg.PreviewProject(worktree.ID, opts.settings)
	}
	if err != nil {
		if errors.Is(err, config.ErrBackendUnavailable) {
			return result, backendError
		}
		return result, err
	}
	client := daemon.Client{RuntimeDir: runtimeDir}
	request := daemon.OnboardingRequest{ProjectID: worktree.ID, Checkout: worktree.Root,
		ConfigFile: paths.ConfigFile, DataDir: paths.DataDir, Name: draft.Name, Settings: opts.settings}
	receipt, err := opts.reachDaemon(ctx, global, host, protected, client, request, &result.Daemon)
	if err != nil {
		if errors.Is(err, daemon.ErrUncertainWrite) || errors.Is(err, service.ErrUncertain) {
			result.Status = "uncertain"
			result.NextSteps = append(result.NextSteps, initNextStep{Code: "retry_onboarding", Message: "Rerun init with the same options to reconcile the project, configuration and offer."})
		} else if result.Daemon.Install != nil && result.Daemon.Install.UnitFile == "published" {
			result.Status = "partial"
		}
		return result, err
	}
	result.OnboardingReceipt = receipt
	if receipt.Failure != "" {
		if receipt.Config != nil {
			result.Status = "partial"
		}
		if receipt.Failure == daemon.OnboardingConfigUnsure {
			result.Status = "uncertain"
		}
		return result, initDaemonProblems[receipt.Failure]
	}

	result.NextSteps = append(result.NextSteps, initNextStep{
		Code: "deployment_probe_investigation", Message: "Review the project inbox offer. Configure roles.deployment-probe, then run shipit project probe investigate to start setup.", InboxID: receipt.OfferID,
	})
	if len(receipt.Config.Roles) == 0 {
		result.NextSteps = append(result.NextSteps, initNextStep{Code: "configure_routing", Message: "Set the project's role routes before starting work."})
	}
	if err := skills.ValidateOptions(opts.skills); err != nil {
		result.Status = "partial"
		return result, initSkillOptionsProblem(err)
	}
	if err := selectInstallFlow(ctx, client, paths.ConfigFile, opts.skills.Project); err != nil {
		result.Status = "partial"
		return result, err
	}
	result.Skills, err = skills.Install(ctx, opts.skills)
	if err != nil {
		result.Skills = []skills.TargetResult{}
		result.Status = "partial"
		return result, skillSourceProblem(err.Error())
	}
	for _, target := range result.Skills {
		if target.Status != skills.Complete {
			result.Status = "partial"
			result.NextSteps = append(result.NextSteps, initNextStep{Code: "retry_skills", Message: initSkillsProblem.Message})
			return result, initSkillsProblem
		}
	}
	result.Status = "complete"
	return result, nil
}

func initSkillOptionsProblem(err error) error {
	if errors.Is(err, project.ErrRepositoryWritePath) {
		return initRepositoryPath
	}
	return initSkillOptions
}

func (opts initOptions) reachDaemon(ctx context.Context, global globalOptions, host serviceHost,
	protected []string, client daemon.Client, request daemon.OnboardingRequest, state *initDaemon) (daemon.OnboardingReceipt, error) {
	receipt, err := client.Onboard(ctx, request)
	if !errors.Is(err, daemon.ErrUncertainWrite) &&
		(err == daemon.ErrUnavailable || errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED)) {
		state.Status = "unavailable"
		if opts.noService {
			return receipt, initForeground
		}
		if err := opts.startService(ctx, global, host, protected, state); err != nil {
			return receipt, err
		}
		receipt, err = client.Onboard(ctx, request)
	}
	switch {
	case errors.Is(err, daemon.ErrUncertainWrite):
		state.Status = "uncertain"
	case err == nil:
		state.Status = "ready"
	}
	return receipt, err
}

func (opts initOptions) startService(ctx context.Context, global globalOptions, host serviceHost, protected []string, state *initDaemon) error {
	if err := service.Available(host.platform); err != nil {
		return err
	}
	dir, err := serviceDirectory(host, opts.unitDir)
	if err != nil {
		return err
	}
	if project.CheckWritePaths(protected, dir) != nil {
		return initRepositoryPath
	}
	paths, err := servicePaths(global, host.executable)
	if err != nil {
		return err
	}
	installed, err := operateService(ctx, host, "install", dir, paths)
	state.Install = &installed
	if err != nil {
		return err
	}
	started, err := operateService(ctx, host, "start", dir, service.DaemonPaths{})
	state.Start = &started
	return err
}

var initDaemonProblems = map[daemon.OnboardingFailure]problem{
	daemon.OnboardingMismatch:     {"daemon_configuration_mismatch", "The daemon owns different configuration or data directories. Use the matching daemon before rerunning init.", 6},
	daemon.OnboardingRepoPath:     initRepositoryPath,
	daemon.OnboardingBackend:      backendError,
	daemon.OnboardingConfig:       {"configuration_error", "The daemon could not read or validate the configuration. Check config.json before rerunning init.", 1},
	daemon.OnboardingConfigWrite:  {"configuration_write", "The daemon could not safely publish the configuration. Check config.json ownership, path and concurrent changes, then rerun init.", 1},
	daemon.OnboardingConfigUnsure: {"configuration_write_uncertain", "The configuration may have been published. Rerun init to reconcile the current file.", 7},
	daemon.OnboardingRegistration: {"onboarding_registration", "The configuration is available. Rerun init to reconcile local registration and execution state.", 1},
	daemon.OnboardingBinding:      {"onboarding_repository_binding", "The project is registered. Verify the saved Git source before retrying its repository binding.", 1},
	daemon.OnboardingOffer:        {"onboarding_offer", "The project is registered. Rerun init to reconcile the deployment-probe offer.", 1},
}

func writeInitProblem(w io.Writer, p problem, structured bool, result initResult) error {
	if structured {
		return writeJSON(w, struct {
			Error      problem    `json:"error"`
			Onboarding initResult `json:"onboarding"`
		}{p, result})
	}
	_, err := fmt.Fprintf(w, "%s\nshipit: %s\n", formatInit(result), p.Message)
	return err
}

func formatInit(result initResult) string {
	var out strings.Builder
	fmt.Fprintf(&out, "Onboarding %s\n", result.Status)
	fmt.Fprintf(&out, "Daemon %s\n", result.Daemon.Status)
	if result.Daemon.Install != nil && result.Daemon.Install.UnitFile != "" {
		fmt.Fprintf(&out, "Service definition %s\n", result.Daemon.Install.UnitFile)
	}
	if result.ProjectID != "" {
		fmt.Fprintf(&out, "Project %s\n", result.ProjectID)
	}
	if result.Project != nil {
		fmt.Fprintf(&out, "Registration %s (%q)\n", result.Registration, result.Project.Name)
	}
	if result.Repository != nil {
		fmt.Fprintf(&out, "Git common directory %q\n", result.Repository.CommonDir)
	}
	if result.Config != nil {
		fmt.Fprintf(&out, "Configuration %s (%s tracking, project concurrency %d)\n", result.ConfigStatus, result.Config.Backend, result.Config.Concurrency)
		for _, role := range slices.Sorted(maps.Keys(result.Config.Roles)) {
			route := result.Config.Roles[role]
			fmt.Fprintf(&out, "  Role %q uses %s\n", role, route.Harness)
			if route.Model != "" {
				fmt.Fprintf(&out, "    Model %q\n", route.Model)
			}
		}
	}
	if result.Execution != nil {
		fmt.Fprintf(&out, "Execution %s\n", result.Execution.State)
	}
	formatSkillTargets(&out, result.Skills)
	for _, next := range result.NextSteps {
		fmt.Fprint(&out, next.Message)
		if next.InboxID != "" {
			fmt.Fprintf(&out, " Inbox entry %s.", next.InboxID)
		}
		fmt.Fprintln(&out)
	}
	return out.String()
}
