package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

const initHelp = `Usage: shipit [global options] init [--repo DIR] [--name NAME] [--backend local]
       [--role ROLE=HARNESS[:MODEL] ...] [--global-role ROLE=HARNESS[:MODEL] ...]
       [--skill-target codex|claude ...] [--skill-backup-dir DIR] [--replace-conflicts | --keep-conflicts]
       [--codex-executable PATH] [--claude-executable PATH]

Register the current Git repository and install project-level Codex and Claude skills.
Routes use codex or claude-code. An omitted model uses the harness default.
Init needs a running daemon. On a terminal it starts one from your shell
when none is running, as bare shipit does. Elsewhere run shipit in a
terminal first.
On a terminal without --json, init asks whether to replace or keep each
conflicting skill; see shipit skills sync --help.
`

var (
	initRepositoryPath = problem{"onboarding_repository_path", "Select Shipit and skill directories outside the repository and its Git metadata.", 1}
	initUnavailable    = problem{"unavailable", "No Shipit daemon is running for the selected directories. Run shipit in a terminal to start it, then rerun init.", 3}
	initSkillOptions   = problem{"onboarding_skill_options", "Check the skill targets, executable overrides and backup directory.", 2}
	initSkillsProblem  = problem{"onboarding_skills", "One or more requested skill installations need attention. Inspect the target results, then rerun init on a terminal to choose, or with --replace-conflicts or --keep-conflicts.", 1}
)

type initOptions struct {
	repo, name, backend string
	settings            config.ProjectChange
	skills              skills.Options
}

type initDaemon struct {
	Status string `json:"status"`
}

type initNextStep struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type initResult struct {
	Version int    `json:"version"`
	Status  string `json:"status"`
	daemon.OnboardingReceipt
	Daemon    initDaemon            `json:"daemon"`
	Skills    []skills.TargetResult `json:"skills"`
	NextSteps []initNextStep        `json:"next_steps"`
}

func initCommand(ctx context.Context, global globalOptions, args []string) (any, error) {
	opts, err := readInitOptions(args, global.json)
	if errors.Is(err, flag.ErrHelp) {
		return helpText(initHelp), nil
	}
	if err != nil {
		return nil, err
	}
	return opts.execute(ctx, global)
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
	if f.NArg() != 0 || finish(structured) != nil {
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

func (opts initOptions) execute(ctx context.Context, global globalOptions) (initResult, error) {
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
	receipt, err := reachDaemon(ctx, client, request, &result.Daemon)
	if err != nil {
		if errors.Is(err, daemon.ErrUncertainWrite) {
			result.Status = "uncertain"
			result.NextSteps = append(result.NextSteps, initNextStep{Code: "retry_onboarding", Message: "Rerun init with the same options to reconcile the project and configuration."})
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

// reachDaemon registers through the running daemon. On an interactive
// terminal it first starts one from this shell when none listens, exactly as
// bare shipit does. Elsewhere it starts nothing.
func reachDaemon(ctx context.Context, client daemon.Client, request daemon.OnboardingRequest, state *initDaemon) (daemon.OnboardingReceipt, error) {
	if _, interactive := interactiveTerminal(terminal.Out); interactive {
		cfg := daemon.Config{DataDir: request.DataDir, RuntimeDir: client.RuntimeDir, ConfigFile: request.ConfigFile}
		if err := ensureDaemon(ctx, client, cfg); err != nil {
			state.Status = "unavailable"
			return daemon.OnboardingReceipt{}, err
		}
	}
	receipt, err := client.Onboard(ctx, request)
	switch {
	case errors.Is(err, daemon.ErrUncertainWrite):
		state.Status = "uncertain"
	case daemonAbsent(err):
		state.Status = "unavailable"
		// Only a free runtime lock means that there is no daemon.
		if held, lockErr := client.RuntimeHeld(); lockErr == nil && held {
			return receipt, daemonTransition(client.RuntimeDir)
		}
		return receipt, initUnavailable
	case err == nil:
		state.Status = "ready"
	}
	return receipt, err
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
		fmt.Fprintln(&out)
	}
	return out.String()
}
