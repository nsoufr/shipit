package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/tracking"
)

// sessionClaude is a fake Claude Code that reopens a run and whose help
// offers --mcp-config, or not.
func sessionClaude(offered bool) string {
	option := ""
	if offered {
		option = " '  --mcp-config <configs...>  Load MCP servers from JSON files or strings'"
	}
	return `#!/bin/sh
case "$1" in
--version) echo '2.1.357 (Claude Code)'; exit 0;;
--help) printf '%s\n' 'Usage: claude [options] [prompt]' '  -r, --resume [value]  Resume by session ID'` + option + `; exit 0;;
esac
exit 9
`
}

// sessionServer is the registration a session of the fixture's card gets.
func sessionServer(f *dispatchFixture, actor string) (claude string, codex []string) {
	args := []string{"--config-dir", "/fixture/con fig", "--runtime-dir", "/fixture/run time", "mcp", "--scope", "session", "--project-id", string(f.owner), "--task-id", string(f.task.ID), "--actor", actor}
	list := `["` + strings.Join(args, `","`) + `"]`
	return `--mcp-config={"mcpServers":{"shipit":{"command":"/fixture/ship it","args":` + list + `}}}`,
		[]string{"-c", `mcp_servers.shipit.command="/fixture/ship it"`, "-c", "mcp_servers.shipit.args=" + list}
}

func cardToolsSettings(t *testing.T, f *dispatchFixture, launch string) {
	t.Helper()
	f.sessions.server = harness.CardServer{Executable: "/fixture/ship it", ConfigDir: "/fixture/con fig", RuntimeDir: "/fixture/run time"}
	f.sessions.configFile = filepath.Join(filepath.Dir(f.repo), "card-tools.json")
	resourceOK(t, os.WriteFile(f.sessions.configFile, []byte(`{"version":1,"projects":{"`+string(f.owner)+`":{"roles":{},"launch":`+launch+`}}}`), 0600))
}

// A dispatch and a resume whose launch profile sets shipit_mcp get the card
// server of their card in scope session: no credential, nothing approved
// and nothing required.
func TestTask82DispatchSessionsRegisterTheCardServer(t *testing.T) {
	f := newDispatchFixture(t, true)
	ctx := t.Context()
	resourceOK(t, os.WriteFile(filepath.Join(f.bin, "claude"), []byte(sessionClaude(true)), 0700))
	cardToolsSettings(t, f, `{"claude-code":{"default":{"shipit_mcp":true,"model":"opus"}},"codex":{"phases":{"`+string(f.task.Phase)+`":{"shipit_mcp":true}}}}`)

	// The actor is the dispatch's skill, and the harness without one.
	_, err := f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	registration, _ := sessionServer(f, "shipit-investigate")
	if spec := f.host.spec(t); !slices.Equal(spec.Argv, []string{filepath.Join(f.bin, "claude"), registration, "--model", "opus", "/shipit-investigate Shipit task"}) {
		t.Fatalf("dispatch with a skill: %q", spec.Argv)
	}
	custom := f.dispatch()
	custom.Skill, custom.Prompt = "", "Shipit task: look at it"
	_, err = f.client.StartDispatchSession(ctx, custom)
	resourceOK(t, err)
	registration, _ = sessionServer(f, "claude")
	if spec := f.host.spec(t); !slices.Equal(spec.Argv, []string{filepath.Join(f.bin, "claude"), registration, "--model", "opus", "Shipit task: look at it"}) {
		t.Fatalf("custom dispatch: %q", spec.Argv)
	}
	_, err = f.client.StartDispatchSession(ctx, f.resume())
	resourceOK(t, err)
	_, overrides := sessionServer(f, "codex")
	spec := f.host.spec(t)
	if want := slices.Concat([]string{filepath.Join(f.bin, "codex"), "resume", "-c", "tui.keymap.global.open_agents=[]"}, overrides, []string{dispatchConversation}); !slices.Equal(spec.Argv, want) {
		t.Fatalf("resume: %q, want %q", spec.Argv, want)
	}
	// A session is told to approve nothing and gets no credential.
	for _, entry := range slices.Concat(spec.Argv, spec.Env) {
		if strings.Contains(entry, "CREDENTIAL") || strings.Contains(entry, "approval") || strings.Contains(entry, "required") || strings.Contains(entry, "allowedTools") {
			t.Fatalf("a session was given %q", entry)
		}
	}

	// A Claude Code whose help does not offer the option is refused, with
	// its own reason, and nothing starts. Codex is not affected.
	resourceOK(t, os.WriteFile(filepath.Join(f.bin, "claude"), []byte(sessionClaude(false)), 0700))
	started, _, _ := f.host.count()
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchCardTools)
	if after, _, _ := f.host.count(); after != started {
		t.Fatal("a refused dispatch started a session")
	}
	codex := f.dispatch()
	codex.Harness = "codex"
	_, err = f.client.StartDispatchSession(ctx, codex)
	resourceOK(t, err)
	// A Claude Code that is not there is still reported as that.
	resourceOK(t, os.Remove(filepath.Join(f.bin, "claude")))
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	resourceError(t, err, ErrDispatchHarness)

	// Without the setting nothing is registered and nothing is probed.
	resourceOK(t, os.WriteFile(filepath.Join(f.bin, "claude"), []byte(sessionClaude(false)), 0700))
	cardToolsSettings(t, f, `{"claude-code":{"default":{"model":"opus"}}}`)
	_, err = f.client.StartDispatchSession(ctx, f.dispatch())
	resourceOK(t, err)
	if spec := f.host.spec(t); !slices.Equal(spec.Argv, []string{filepath.Join(f.bin, "claude"), "--model", "opus", "/shipit-investigate Shipit task"}) {
		t.Fatalf("without the setting: %q", spec.Argv)
	}
}

// The reopened conversation of an ended run is a session a person started:
// it gets the card server in scope session, with the harness as actor.
func TestTask82ReopenedRunsRegisterTheCardServer(t *testing.T) {
	for adapter, session := range map[string]string{"codex": codexFixtureThread, "claude": claudeFixtureSession} {
		t.Run(adapter, func(t *testing.T) {
			f := newRunSessionFixture(t, adapter, true)
			resourceOK(t, os.WriteFile(filepath.Join(f.bin, "claude"), []byte(sessionClaude(true)), 0700))
			cardToolsSettings(t, f.dispatchFixture, `{"claude-code":{"default":{"shipit_mcp":true}},"codex":{"default":{"shipit_mcp":true}}}`)
			_, err := f.client.OpenRunSession(t.Context(), f.request())
			resourceOK(t, err)
			registration, overrides := sessionServer(f.dispatchFixture, adapter)
			spec := f.host.spec(t)
			want := []string{filepath.Join(f.bin, "claude"), registration, "--resume", session}
			if adapter == "codex" {
				want = slices.Concat([]string{filepath.Join(f.bin, "codex"), "resume", "--no-daemon", "--cd", f.place.Worktree}, overrides, []string{session})
				if slices.Contains(spec.Argv, "tui.keymap.global.open_agents=[]") {
					want = slices.Insert(want, 5, "-c", "tui.keymap.global.open_agents=[]")
				}
			}
			if !slices.Equal(spec.Argv, want) {
				t.Fatalf("reopened run: %q, want %q", spec.Argv, want)
			}
		})
	}
	// A Claude Code that cannot take the server reopens nothing.
	f := newRunSessionFixture(t, "claude", true)
	cardToolsSettings(t, f.dispatchFixture, `{"claude-code":{"default":{"shipit_mcp":true}}}`)
	f.refused(t, ErrDispatchCardTools)
	var none tracking.DispatchSession
	if record, err := f.client.OpenRunSession(t.Context(), f.request()); err == nil || record != none {
		t.Fatalf("refused again: %+v, %v", record, err)
	}
}

// A card server whose registration cannot be written on a command line is
// refused with its own reason, not as a harness that is missing from PATH
// or too old to resume, and nothing starts.
func TestTask82UnencodableCardServerIsRefusedByName(t *testing.T) {
	f := newRunSessionFixture(t, "claude", true)
	resourceOK(t, os.WriteFile(filepath.Join(f.bin, "claude"), []byte(sessionClaude(true)), 0700))
	cardToolsSettings(t, f.dispatchFixture, `{"claude-code":{"default":{"shipit_mcp":true}},"codex":{"default":{"shipit_mcp":true}}}`)
	started, _, _ := f.host.count()
	refused := func(name string, err error) {
		t.Helper()
		if err == nil || errors.Is(err, ErrDispatchHarness) || errors.Is(err, harness.ErrNativeIncompatible) ||
			!strings.Contains(err.Error(), "card server") || !strings.Contains(err.Error(), "cannot be registered") {
			t.Errorf("%s with a card server that cannot be registered: %v", name, err)
		}
	}
	for name, change := range map[string]func(*harness.CardServer){
		"an executable that is not text":         func(s *harness.CardServer) { s.Executable = "/fixture/ship\xffit" },
		"a relative executable":                  func(s *harness.CardServer) { s.Executable = "shipit" },
		"a configuration directory with NUL":     func(s *harness.CardServer) { s.ConfigDir = "/fixture/con\x00fig" },
		"a runtime directory that is not a path": func(s *harness.CardServer) { s.RuntimeDir = "run" },
	} {
		f.sessions.server = harness.CardServer{Executable: "/fixture/ship it", ConfigDir: "/fixture/con fig", RuntimeDir: "/fixture/run time"}
		change(&f.sessions.server)
		_, err := f.client.StartDispatchSession(t.Context(), f.dispatch())
		refused("dispatch with "+name, err)
		_, err = f.client.StartDispatchSession(t.Context(), f.resume())
		refused("resume with "+name, err)
		_, err = f.client.OpenRunSession(t.Context(), f.request())
		refused("reopened run with "+name, err)
	}
	if after, _, _ := f.host.count(); after != started {
		t.Fatal("a refused launch started a session")
	}
	// Without the setting the same daemon registers nothing and starts.
	cardToolsSettings(t, f.dispatchFixture, `{"claude-code":{"default":{"model":"opus"}}}`)
	f.sessions.server.Executable = "shipit"
	_, err := f.client.StartDispatchSession(t.Context(), f.dispatch())
	resourceOK(t, err)
}
