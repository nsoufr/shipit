package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// mcpOverviewClaude is a fake Claude Code whose help offers --mcp-config,
// or not. It starts no session of its own.
func mcpOverviewClaude(offered bool) string {
	option := ""
	if offered {
		option = " '  --mcp-config <configs...>  Load MCP servers from JSON files or strings'"
	}
	return "#!/bin/sh\ncase \"$1\" in\n--version) echo '2.1.357 (Claude Code)'; exit 0;;\n" +
		"--help) printf '%s\\n' 'Usage: claude [options] [prompt]' '  -r, --resume [value]  Resume by session ID'" + option + "; exit 0;;\nesac\nexit 0\n"
}

// Without tmux the overview starts the session itself, in the foreground,
// and registers the card server of the session's card as the daemon does:
// scope session, no credential, nothing approved.
func TestMCPForegroundSessionsRegisterTheCardServerCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	root, err := filepath.EvalSymlinks(repo)
	sessionOK(t, err)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	cmd := f.command(t, append([]string{"init"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	if got := runCommand(t, cmd); got.code != 0 {
		t.Fatalf("onboarding: %#v", got)
	}
	client := daemon.Client{RuntimeDir: f.run}
	card, err := client.CreateTask(t.Context(), owner.ID, tracking.NewTask{Title: "Card tools", Phase: tracking.PhaseQA})
	sessionOK(t, err)
	bin := dispatchPath(t, f, "mcp-bin", map[string]string{"claude": mcpOverviewClaude(true), "codex": dispatchHarness})
	t.Setenv("PATH", bin)
	settingsPath := filepath.Join(f.root, "mcp-config.json")
	sessionOK(t, os.WriteFile(settingsPath, []byte(`{"version":1,"projects":{"`+string(owner.ID)+`":{"roles":{},"launch":{
		"claude-code":{"default":{"shipit_mcp":true,"model":"opus"}},
		"codex":{"phases":{"qa":{"shipit_mcp":true}}}}}}}`), 0600))
	settings, err := config.Load(settingsPath)
	sessionOK(t, err)
	self, err := os.Executable()
	sessionOK(t, err)
	server := func(actor string) (string, []string) {
		args := []string{"--config-dir", f.root, "--runtime-dir", f.run, "mcp", "--scope", "session", "--project-id", string(owner.ID), "--task-id", string(card.ID), "--actor", actor}
		list := `["` + strings.Join(args, `","`) + `"]`
		return `--mcp-config={"mcpServers":{"shipit":{"command":"` + self + `","args":` + list + `}}}`,
			[]string{"-c", `mcp_servers.shipit.command="` + self + `"`, "-c", "mcp_servers.shipit.args=" + list}
	}
	host := &recordingHost{}
	keys := &codexKeys{checked: true}

	// The actor is the dispatch's skill, and the harness without one.
	request := overview.Dispatch{ProjectID: owner.ID, TaskID: card.ID, Harness: overview.Claude, Skill: "shipit-qa", Prompt: "brief", Dir: homeDir(root), Phase: tracking.PhaseQA}
	_, _, err = runDispatch(t.Context(), client, settings, host, keys, request, settingsPath)
	sessionOK(t, err)
	registration, _ := server("shipit-qa")
	host.launched(t, root, filepath.Join(bin, "claude"), registration, "--model", "opus", "brief")
	request.Skill, request.Harness = "", overview.Codex
	_, _, err = runDispatch(t.Context(), client, settings, host, keys, request, settingsPath)
	sessionOK(t, err)
	_, overrides := server("codex")
	host.launched(t, root, slices.Concat([]string{filepath.Join(bin, "codex")}, overrides, []string{"brief"})...)
	// A resume is a session of the card too.
	reopen := overview.Reopen{ProjectID: owner.ID, TaskID: card.ID, Phase: tracking.PhaseQA,
		Conversation: conversations.Conversation{Harness: "claude", ID: "22222222-2222-4222-8222-222222222222", Dir: root}}
	_, _, err = runReopen(t.Context(), client, settings, host, keys, reopen, settingsPath)
	sessionOK(t, err)
	registration, _ = server("claude")
	host.launched(t, root, filepath.Join(bin, "claude"), registration, "--model", "opus", "--resume", reopen.Conversation.ID)
	for _, spec := range host.specs {
		for _, entry := range slices.Concat(spec.Argv, spec.Env) {
			if strings.HasPrefix(entry, daemon.FlowLeaseEnv+"=") || strings.Contains(entry, "allowedTools") || strings.Contains(entry, "required") || strings.Contains(entry, "approval") {
				t.Fatalf("a foreground session was given %q", entry)
			}
		}
	}
	// Another phase of Codex has no setting, so nothing is registered.
	request.Phase = tracking.PhaseBuild
	_, _, err = runDispatch(t.Context(), client, settings, host, keys, request, "")
	sessionOK(t, err)
	host.launched(t, root, filepath.Join(bin, "codex"), "brief")

	// A Claude Code whose help does not offer the option starts nothing.
	sessionOK(t, os.WriteFile(filepath.Join(bin, "claude"), []byte(mcpOverviewClaude(false)), 0700))
	started := len(host.specs)
	var known problem
	want := problem{"launch_card_tools", "Claude cannot take the Shipit MCP server that shipit_mcp enables in the project's launch settings: " +
		"its help does not offer --mcp-config. Upgrade Claude, or remove shipit_mcp from launch in config.json.", 4}
	request.Harness, request.Phase = overview.Claude, tracking.PhaseQA
	if _, _, err := runDispatch(t.Context(), client, settings, host, keys, request, ""); !errors.As(err, &known) || known != want {
		t.Fatalf("dispatch to a Claude Code without the option: %v", err)
	}
	if _, _, err := runReopen(t.Context(), client, settings, host, keys, reopen, ""); !errors.As(err, &known) || known != want {
		t.Fatalf("resume in a Claude Code without the option: %v", err)
	}
	if len(host.specs) != started {
		t.Fatalf("refused launches started %d sessions", len(host.specs)-started)
	}
	// Neither does a Shipit that cannot name its own executable.
	sessionOK(t, os.WriteFile(filepath.Join(bin, "claude"), []byte(mcpOverviewClaude(true)), 0700))
	overviewExecutable = func() (string, error) { return "", os.ErrNotExist }
	_, _, dispatchErr := runDispatch(t.Context(), client, settings, host, keys, request, "")
	_, _, reopenErr := runReopen(t.Context(), client, settings, host, keys, reopen, "")
	overviewExecutable = os.Executable
	for _, err := range []error{dispatchErr, reopenErr} {
		if !errors.As(err, &known) || known.Code != "launch_executable" || known.exit != 1 || !strings.Contains(known.Message, "Claude was not started") {
			t.Fatalf("without an executable: %v", err)
		}
	}
	if len(host.specs) != started {
		t.Fatalf("refused launches started %d sessions", len(host.specs)-started)
	}
	// Nor does one whose executable or configuration directory no command
	// line can name: that is said, and not that Claude is missing from PATH.
	unwritable := problem{"launch_card_server", "Shipit cannot register the Shipit MCP server that shipit_mcp enables in the project's launch settings, so " +
		"Claude was not started: the path of the Shipit executable or of its configuration or runtime directory is not an absolute path of plain text, " +
		"or the session's skill name is not plain text. Install Shipit and keep its directories under paths without such bytes, " +
		"or remove shipit_mcp from launch in config.json.", 4}
	overviewExecutable = func() (string, error) { return "/fixture/ship\xffit", nil }
	_, _, dispatchErr = runDispatch(t.Context(), client, settings, host, keys, request, settingsPath)
	_, _, reopenErr = runReopen(t.Context(), client, settings, host, keys, reopen, settingsPath)
	overviewExecutable = os.Executable
	_, _, directoryErr := runReopen(t.Context(), client, settings, host, keys, reopen, filepath.Join(f.root, "con\x00fig", "config.json"))
	for _, err := range []error{dispatchErr, reopenErr, directoryErr} {
		if !errors.As(err, &known) || known != unwritable || strings.Contains(known.Message, "not on PATH") {
			t.Fatalf("with a server that cannot be registered: %v", err)
		}
	}
	if len(host.specs) != started {
		t.Fatalf("refused launches started %d sessions", len(host.specs)-started)
	}
	// A Claude Code that is not there is still reported as that.
	sessionOK(t, os.Remove(filepath.Join(bin, "claude")))
	if _, _, err := runDispatch(t.Context(), client, settings, host, keys, request, ""); !errors.As(err, &known) || known.Code != "dispatch_cli" {
		t.Fatalf("missing Claude Code: %v", err)
	}

	// The daemon's refusal reads the same from a dispatch and from a
	// reopened run.
	if got := dispatchRefusal(daemon.ErrDispatchCardTools, "Claude", false); got != want {
		t.Fatalf("daemon refusal of a dispatch = %+v", got)
	}
	if got := runRefusal(daemon.ErrDispatchCardTools, "Claude"); got != want {
		t.Fatalf("daemon refusal of a reopened run = %+v", got)
	}
	if got := dispatchRefusal(daemon.ErrDispatchCardServer, "Claude", false); got != unwritable {
		t.Fatalf("daemon refusal of a dispatch whose server cannot be registered = %+v", got)
	}
	if got := runRefusal(daemon.ErrDispatchCardServer, "Claude"); got != unwritable {
		t.Fatalf("daemon refusal of a reopened run whose server cannot be registered = %+v", got)
	}
	var _ sessionhost.Host = host
}
