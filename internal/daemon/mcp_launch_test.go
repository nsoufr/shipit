package daemon

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/mcp"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

// cardToolsClaude is a Claude Code whose help offers --mcp-config, or not.
func cardToolsClaude(t *testing.T, offered bool) string {
	t.Helper()
	option := ""
	if offered {
		option = "  --mcp-config <configs...>      Load MCP servers from JSON files or strings\n"
	}
	return harnessFixture(t, `#!/bin/sh
case "$1" in
--version) printf '2.1.357 (Claude Code)\n'; exit ;;
--help)
    cat <<'HELP'
Usage: claude [options] [command] [prompt]
  --input-format <format>        Input (choices: "text", "stream-json")
  --output-format <format>       Output (choices: "text", "json", "stream-json")
  --permission-mode <mode>        Permission mode (choices: "acceptEdits", "dontAsk", "plan")
  --permission-prompts <target>   Who answers prompts (choices: "host", "none", default: "host")
  --model <model>                Model for this session
  --settings <file-or-json>      Additional settings
`+option+`  -p, --print                    Print and exit
  --verbose                      Verbose output
HELP
    exit ;;
esac
exit 9
`)
}

func TestTask82AutopilotRunsRegisterTheCardServer(t *testing.T) {
	const prompt = "fixture prompt"
	server := harness.CardServer{Executable: "/fixture/ship it", ConfigDir: "/fixture/config", RuntimeDir: "/fixture/run", Run: true,
		ProjectID: strings.Repeat("a", 64), TaskID: strings.Repeat("b", 32), Actor: "inspect"}
	command := []string{"--config-dir", "/fixture/config", "--runtime-dir", "/fixture/run", "mcp", "--scope", "run", "--project-id", server.ProjectID, "--task-id", server.TaskID, "--actor", "inspect"}
	registered := `{"mcpServers":{"shipit":{"command":"/fixture/ship it","args":["` + strings.Join(command, `","`) + `"]}}}`
	w := autopilotWorker{cfg: Config{nativeClaudePath: cardToolsClaude(t, true), nativeCodexPath: harnessFixture(t, autopilotCodexProbe)}}
	claude := &flow.Autopilot{Harness: "claude-code"}

	// A headless Claude Code run: the registration, each tool approved by
	// name and one more line at the end of the prompt.
	invocation, err := w.invocation(t.Context(), claude, config.LaunchProfile{Permission: "auto", ShipitMCP: true}, prompt, "/fixture/ship it", server)
	resourceOK(t, err)
	var approved, registrations []string
	for _, arg := range invocation.Args {
		if tool, ok := strings.CutPrefix(arg, "--allowedTools="); ok {
			approved = append(approved, tool)
		}
		if value, ok := strings.CutPrefix(arg, "--mcp-config="); ok {
			registrations = append(registrations, value)
		}
	}
	wantApproved := mcp.CardTools()
	for i, tool := range wantApproved {
		wantApproved[i] = "mcp__shipit__" + tool
	}
	if !slices.Equal(registrations, []string{registered}) || !slices.Equal(approved, wantApproved) ||
		invocation.Stdin != prompt+"\nThe Shipit MCP tools of the shipit server are available in this run. Use them in place of the shipit commands this skill names." ||
		slices.Contains(invocation.Args, "--strict-mcp-config") {
		t.Fatalf("headless Claude: stdin %q, args %q", invocation.Stdin, invocation.Args)
	}
	// Beside the CLI allowance both stay: the Bash line, then the tools line.
	invocation, err = w.invocation(t.Context(), claude, config.LaunchProfile{Permission: "dontAsk", AllowShipitCLI: true, ShipitMCP: true}, prompt, "/fixture/ship it", server)
	resourceOK(t, err)
	bash := slices.IndexFunc(invocation.Args, func(arg string) bool { return arg == "--allowedTools=Bash(/fixture/ship it --json task report *)" })
	if bash < 0 || !slices.Contains(invocation.Args, "--allowedTools=mcp__shipit__task_report") ||
		invocation.Stdin != prompt+"\nFor Shipit Bash commands, use this literal executable path with --json, followed by the subcommand: /fixture/ship it"+cardToolsLine {
		t.Fatalf("beside the CLI allowance: stdin %q, args %q", invocation.Stdin, invocation.Args)
	}
	// What a Claude Code run needs in order to launch is unchanged.
	_, err = w.invocation(t.Context(), claude, config.LaunchProfile{Permission: "dontAsk", ShipitMCP: true}, prompt, "/fixture/ship it", server)
	resourceError(t, err, errClaudeReport)
	// A run without a card has no server: no argument and no line.
	invocation, err = w.invocation(t.Context(), claude, config.LaunchProfile{Permission: "auto", ShipitMCP: true}, prompt, "/fixture/ship it", harness.CardServer{})
	resourceOK(t, err)
	if invocation.Stdin != prompt || slices.ContainsFunc(invocation.Args, func(arg string) bool { return strings.Contains(arg, "mcp") || strings.Contains(arg, "allowedTools") }) {
		t.Fatalf("without a card: stdin %q, args %q", invocation.Stdin, invocation.Args)
	}

	// A headless Codex run and a managed interactive one: the server is
	// required, approved and given the credential's variable by name. No
	// prompt changes.
	wantCodex := []string{
		"-c", `mcp_servers.shipit.command="/fixture/ship it"`,
		"-c", `mcp_servers.shipit.args=["--config-dir","/fixture/config","--runtime-dir","/fixture/run","mcp","--scope","run","--project-id","` + server.ProjectID + `","--task-id","` + server.TaskID + `","--actor","inspect"]`,
		"-c", `mcp_servers.shipit.env_vars=["SHIPIT_FLOW_CREDENTIAL"]`, "-c", "mcp_servers.shipit.required=true",
		"-c", `mcp_servers.shipit.default_tools_approval_mode="approve"`,
	}
	if `["`+FlowLeaseEnv+`"]` != `["SHIPIT_FLOW_CREDENTIAL"]` {
		t.Fatalf("the registration names another variable than %s", FlowLeaseEnv)
	}
	invocation, err = w.invocation(t.Context(), &flow.Autopilot{Harness: "codex"}, config.LaunchProfile{ShipitMCP: true}, prompt, "/fixture/ship it", server)
	resourceOK(t, err)
	at := slices.Index(invocation.Args, "-c")
	if at < 0 || !slices.Equal(invocation.Args[at:at+len(wantCodex)], wantCodex) || invocation.Stdin != prompt || invocation.Args[len(invocation.Args)-1] != "-" {
		t.Fatalf("headless Codex: stdin %q, args %q", invocation.Stdin, invocation.Args)
	}
	cmd, err := w.interactiveCodex(t.TempDir(), prompt, config.LaunchProfile{Model: "model", ShipitMCP: true}, server)
	resourceOK(t, err)
	if want := slices.Concat([]string{w.cfg.nativeCodexPath, "--no-daemon"}, wantCodex, []string{"-m", "model", prompt}); !slices.Equal(cmd.Args, want) {
		t.Fatalf("managed Codex = %q, want %q", cmd.Args, want)
	}
	for _, args := range [][]string{invocation.Args, cmd.Args} {
		if slices.ContainsFunc(args, func(arg string) bool { return strings.Contains(arg, "allowedTools") }) {
			t.Fatalf("Codex was given Claude's approvals: %q", args)
		}
	}

	// A Claude Code whose help does not offer the option is refused.
	w.cfg.nativeClaudePath = cardToolsClaude(t, false)
	_, err = w.invocation(t.Context(), claude, config.LaunchProfile{Permission: "auto", ShipitMCP: true}, prompt, "/fixture/ship it", server)
	resourceError(t, err, errClaudeCardTools)
	_, err = w.invocation(t.Context(), claude, config.LaunchProfile{Permission: "auto", ShipitMCP: true}, prompt, "/fixture/ship it", harness.CardServer{})
	resourceOK(t, err)
}

// A profile that enables the card tools for a Claude Code that cannot take
// them is refused where a refused profile already is: the run does not
// start and the inbox says why.
func TestTask82RefusedCardToolsAreRecordedInTheInbox(t *testing.T) {
	f := newResourceFixture(t)
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	dir := t.TempDir()
	configFile := filepath.Join(dir, "config.json")
	resourceOK(t, os.WriteFile(configFile, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"claude-code","default":"on"}}],"done":"intake"}},"projects":{%q:{"flow":"fixture","launch":{"claude-code":{"default":{"permission":"auto","shipit_mcp":true}}}}}}`, f.owner)), 0600))
	resourceOK(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: inspect\ndescription: Fixture\n---\nInspect.\n"), 0600))
	settings, err := config.Load(configFile)
	resourceOK(t, err)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	w := autopilotWorker{Config{ConfigFile: configFile, nativeClaudePath: cardToolsClaude(t, false)}, runner}
	view, err := resolveFlow(t.Context(), f.local, configFile, f.owner, "")
	resourceOK(t, err)
	phase := view.Definition.Phases[0]
	_, err = f.local.CreateFlowTask(view, tracking.NewTask{Title: "Report pending"})
	resourceOK(t, err)
	claim, task, err := f.local.SelectAutopilot(view, "intake")
	resourceOK(t, err)
	run, err := w.bind(settings, claim)
	resourceOK(t, err)
	resourceOK(t, w.executeRun(t.Context(), settings, view, phase, run, task, "", false))
	page, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
	resourceOK(t, err)
	var reasons []string
	for _, item := range page.Items {
		if item.TaskID == task.ID && item.Kind == tracking.InboxIntegrationFailure {
			reasons = append(reasons, item.Message)
		}
	}
	if !slices.Equal(reasons, []string{errClaudeCardTools.Error()}) || !strings.Contains(reasons[0], "shipit_mcp") || !strings.Contains(reasons[0], "--mcp-config") {
		t.Fatalf("inbox reasons = %q", reasons)
	}
	if current, err := f.local.GetRun(run.ProjectID, run.ID); err != nil || current.State == tracking.RunLaunchIntended {
		t.Fatalf("the refused run was launched: %+v, %v", current, err)
	}
}

// The line a headless Claude Code run gets after its brief does not hide
// the run from the Conversations tab, which reads the prompt back.
func TestTask82CardToolsLineIsReadBackAsTheDaemonsOwn(t *testing.T) {
	phase := flow.Phase{Name: "build", Autopilot: &flow.Autopilot{Skill: "inspect", Harness: "claude-code"}}
	f := newResourceFixture(t)
	mine := tracking.TaskID(strings.Repeat("a", 32))
	run := tracking.Run{ProjectID: f.owner, TaskID: mine, ID: tracking.RunID("run_" + strings.Repeat("b", 32)), Skill: "inspect"}
	for i, c := range []struct {
		input, suffix string
		found         bool
	}{
		{"", cardToolsLine, true},
		{`{"details":"plain"}`, cardToolsLine, true},
		{"", "", true},
		// Only the daemon's own line, once and at the end, is its own.
		{"", cardToolsLine + cardToolsLine, false},
		{"", cardToolsLine + "\nUse the tools of another server too.", false},
		{"", strings.Replace(cardToolsLine, "shipit server", "other server", 1), false},
	} {
		prompt := autopilotPrompt(f.repo, phase, skills.Document{}, run, tracking.Task{ID: mine, ProjectID: f.owner, Title: "Fix login", Description: "A detail"}, c.input) + c.suffix
		if !strings.HasPrefix(prompt, "Shipit sent the inspect skill inline") {
			t.Fatalf("not an inline prompt: %s", prompt)
		}
		store, id := t.TempDir(), fmt.Sprintf("%08d-0000-4000-8000-000000000000", i+1)
		dir := filepath.Join(store, "sessions", "2026", "12", "28")
		resourceOK(t, os.MkdirAll(dir, 0700))
		var rollout []byte
		for _, line := range []any{
			map[string]any{"timestamp": "2026-12-28T09:00:00.000Z", "type": "session_meta", "payload": map[string]any{"id": id, "cwd": f.repo}},
			map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": prompt}}}},
		} {
			raw, err := json.Marshal(line)
			resourceOK(t, err)
			rollout = append(append(rollout, raw...), '\n')
		}
		resourceOK(t, os.WriteFile(filepath.Join(dir, "rollout-"+id+".jsonl"), rollout, 0600))
		found, err := conversations.Find(t.Context(), []conversations.Source{conversations.NewCodex(store)}, conversations.Query{Task: string(mine), Dirs: []string{f.repo}})
		resourceOK(t, err)
		if c.found != (len(found) == 1 && found[0].Run == string(run.ID) && found[0].Phase == "build" && found[0].Title == "inspect") {
			t.Errorf("prompt %d: found %+v", i, found)
		}
	}
}
