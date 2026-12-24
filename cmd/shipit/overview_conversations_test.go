package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// conversationHarness is a fake Claude Code 2.1.341 that offers
// --session-id, or a fake Codex that takes the keymap override. Launches
// record the working directory, Claude's agent view variable and every
// argument, one per line; capability probes record nothing. It never calls
// a model.
const conversationHarness = `#!/bin/sh
case "$1" in
--version) echo '2.1.341 (Claude Code)'; exit 0;;
--help) printf '%s\n' 'Usage: claude [options] [prompt]' '  --session-id <uuid>  Use a specific session ID' '  -r, --resume [value]  Resume'; exit 0;;
-c) [ "$3" = features ] && exit 0;;
esac
{ pwd -P; printf '%s\n' "${CLAUDE_CODE_DISABLE_AGENT_VIEW-}" "$@"; } > "$0.log"
[ -t 0 ] && echo "FIXTURE HARNESS ${0##*/} on a terminal"
read line
exit 0
`

func storeLine(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	sessionOK(t, err)
	return string(data) + "\n"
}

func storeFile(t *testing.T, path, body string, mod time.Time) {
	t.Helper()
	sessionOK(t, os.MkdirAll(filepath.Dir(path), 0o700))
	sessionOK(t, os.WriteFile(path, []byte(body), 0o600))
	sessionOK(t, os.Chtimes(path, mod, mod))
}

func claudeSlug(dir string) string {
	return regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(dir, "-")
}

// The task's conversations in the project's worktrees, recorded in the
// harnesses' own stores, are listed on the task and resumed in background
// sessions in their own directory. A new Claude dispatch names its
// conversation up front. Shipit records nothing.
func TestOverviewConversationsCLISmoke(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("tmux must be on PATH for the background session tests: %v", err)
	}
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	root, err := filepath.EvalSymlinks(repo)
	sessionOK(t, err)
	linkedRoot, err := filepath.EvalSymlinks(linked)
	sessionOK(t, err)
	bin := dispatchPath(t, f, "harness-bin", map[string]string{"claude": conversationHarness, "codex": conversationHarness})
	link := filepath.Join(bin, "tmux")
	sessionOK(t, os.Symlink(tmux, link))
	// The daemon starts the sessions, so the harnesses and tmux are on its
	// PATH, as they are in the shell that starts it.
	server := f.command(t, "daemon")
	server.Env = append(server.Env, "PATH="+bin)
	stop := startCLIDaemon(t, server, f.run)
	defer stop(syscall.SIGTERM)
	onboard := f.command(t, append([]string{"init", "--name", "Conversations Fixture"}, prepareOnboardingSkills(t, f)...)...)
	onboard.Dir = repo
	if got := runCommand(t, onboard); got.code != 0 {
		t.Fatalf("onboarding: %#v", got)
	}
	scope := []string{"--project-id", string(owner.ID)}
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Broken login"}, scope...)...)
	socket := filepath.Join(f.run, "tmux.sock")
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })
	listed := func() string {
		out, _ := exec.Command(tmux, "-S", socket, "list-sessions", "-F", "#{@shipit-task} #{@shipit-kind} #{@shipit-conversation} #{@shipit-phase}").Output()
		return string(out)
	}
	launched := func(name string) []string {
		t.Helper()
		log, err := os.ReadFile(filepath.Join(bin, name+".log"))
		sessionOK(t, err)
		return strings.Split(strings.TrimSuffix(string(log), "\n"), "\n")
	}

	// The stores: a Claude conversation of the task in the main worktree,
	// a Codex rollout of it in the linked worktree, and conversations of
	// another task or in another directory, which are not the task's.
	const claudeID, codexID = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	now := time.Now()
	marker := "Shipit task " + string(task.ID) + " in project " + string(owner.ID)
	claudeUser := func(dir, text string) string {
		return storeLine(t, map[string]any{"type": "user", "cwd": dir, "timestamp": now.UTC().Format(time.RFC3339Nano),
			"message": map[string]any{"role": "user", "content": text}})
	}
	projects := filepath.Join(f.root, "stores", "claude", "projects")
	storeFile(t, filepath.Join(projects, claudeSlug(root), claudeID+".jsonl"), claudeUser(root, "/shipit-shape "+marker+" (shaping, revision 1): Old title")+
		storeLine(t, map[string]any{"type": "custom-title", "customTitle": "Recorded Claude title"}), now.Add(-time.Minute))
	storeFile(t, filepath.Join(projects, claudeSlug(root), "33333333-3333-4333-8333-333333333333.jsonl"),
		claudeUser(root, "Shipit task "+strings.Repeat("f", 32)+" in project"), now)
	elsewhere := t.TempDir()
	storeFile(t, filepath.Join(projects, claudeSlug(elsewhere), "44444444-4444-4444-8444-444444444444.jsonl"), claudeUser(elsewhere, marker), now)
	storeFile(t, filepath.Join(f.root, "stores", "codex", "sessions", "2026", "12", "09", "rollout-2026-12-09T09-00-00-"+codexID+".jsonl"),
		storeLine(t, map[string]any{"type": "session_meta", "payload": map[string]any{"id": codexID, "cwd": linkedRoot, "timestamp": now.UTC().Format(time.RFC3339Nano)}})+
			storeLine(t, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": "Why does " + marker + " fail?"}}),
		now.Add(-2*time.Hour))

	cmd := f.command(t)
	cmd.Dir = repo
	cmd.Env = append(cmd.Env, "PATH="+bin)
	expect, send, _, wait := runOverviewTTY(t, cmd)
	expectReturned := func(status string) {
		t.Helper()
		expect(status)
		// The status can render before the reloaded detail accepts actions.
		expect("Daemon-recorded native runs")
	}
	detach := func() {
		t.Helper()
		time.Sleep(500 * time.Millisecond)
		send("\x02")
		time.Sleep(100 * time.Millisecond)
		send("d")
	}
	expect("Broken login")
	send("\r")
	expect("2 conversations")
	send("v")
	expect("Daemon-recorded native runs")
	expect("Claude · 1m ago")
	expect("“Recorded Claude title”")
	expect("Codex · 2h ago")
	// Enter reviews resuming the newest, then resumes it in its directory.
	send("\r")
	expect("Resume Claude conversation")
	send("\r")
	expect("FIXTURE HARNESS claude on a terminal")
	if got := launched("claude"); !reflect.DeepEqual(got, []string{root, "1", "--resume", claudeID}) {
		t.Fatalf("claude resumed with %q", got)
	}
	detach()
	expect("Claude is still running")
	if got := listed(); got != string(task.ID)+" resume "+claudeID+" backlog\n" {
		t.Fatalf("sessions %q", got)
	}
	// The running conversation is live; Enter on it returns to it.
	expect("live")
	time.Sleep(200 * time.Millisecond)
	send("\x1b[A")
	send("\r")
	expect("Shift+← returns to Shipit")
	send("done\r")
	expectReturned("Claude session ended")
	// The Codex rollout resumes in the linked worktree.
	send("\x1b[B")
	send("\r")
	expect("Resume Codex conversation")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	send("done\r")
	expectReturned("Codex session ended")
	if got := launched("codex"); !reflect.DeepEqual(got, []string{linkedRoot, "", "resume", "-c", "tui.keymap.global.open_agents=[]", codexID}) {
		t.Fatalf("codex resumed with %q", got)
	}
	// Without the harness on the daemon's PATH, the resume says so.
	codex := filepath.Join(bin, "codex")
	sessionOK(t, os.Rename(codex, codex+".off"))
	send("\x1b[B")
	send("\r")
	expect("Resume Codex conversation")
	send("\r")
	expectReturned("Codex is not on PATH for the Shipit daemon.")
	sessionOK(t, os.Rename(codex+".off", codex))
	// A directory that is no longer a worktree of the project is refused.
	sessionOK(t, os.RemoveAll(linked))
	sessionOK(t, os.Remove(filepath.Join(bin, "codex.log")))
	send("\x1b[B")
	send("\r")
	expect("Resume Codex conversation")
	send("\r")
	expectReturned("no longer a worktree of this project")
	if _, err := os.Stat(filepath.Join(bin, "codex.log")); !os.IsNotExist(err) {
		t.Fatalf("codex ran: %v", err)
	}
	// A new Claude dispatch names its conversation, and its session maps
	// to it.
	send("s")
	expect("Run shipit-investigate in Claude")
	send("\r")
	expect("FIXTURE HARNESS claude on a terminal")
	got := launched("claude")
	if len(got) != 5 || got[0] != root || got[1] != "1" || got[2] != "--session-id" || !regexp.MustCompile(`^[0-9a-f-]{36}$`).MatchString(got[3]) ||
		!strings.HasPrefix(got[4], "/shipit-investigate "+marker) {
		t.Fatalf("claude dispatched with %q", got)
	}
	detach()
	expect("Claude is still running")
	if sessions := listed(); sessions != string(task.ID)+" shipit-investigate "+got[3]+" backlog\n" {
		t.Fatalf("sessions %q", sessions)
	}
	send("x")
	expect("End Claude session")
	send("y")
	// The renderer can preserve "Claude " from the previous status line.
	expect("session ended")
	if sessions := listed(); sessions != "" {
		t.Fatalf("ended Claude session still listed: %q", sessions)
	}
	// Codex starts without a conversation label. The launch token in the
	// real prompt must bind the first stored message to the tmux session.
	send("h")
	expect("Codex")
	send("s")
	expect("Run shipit-investigate in Codex")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	codexLaunch := launched("codex")
	prompt := codexLaunch[len(codexLaunch)-1]
	match := regexp.MustCompile(`, session ([0-9a-f-]{36})\):`).FindStringSubmatch(prompt)
	if match == nil {
		t.Fatalf("fresh dispatch prompt had no session token: %q", prompt)
	}
	token, err := exec.Command(tmux, "-S", socket, "list-sessions", "-F", "#{@shipit-dispatch-token}").Output()
	sessionOK(t, err)
	if strings.TrimSpace(string(token)) != match[1] {
		t.Fatalf("tmux token %q did not match prompt %q", token, match[1])
	}
	const freshID = "55555555-5555-4555-8555-555555555555"
	freshRollout := filepath.Join(f.root, "stores", "codex", "sessions", "2026", "12", "10", "rollout-fresh.jsonl")
	storeFile(t, freshRollout,
		storeLine(t, map[string]any{"type": "session_meta", "payload": map[string]string{"id": freshID, "cwd": root}})+
			storeLine(t, map[string]any{"type": "event_msg", "payload": map[string]string{"type": "user_message", "message": prompt}}), now.Add(time.Minute))
	detach()
	expect("Codex is still running")
	expect("\x1b[32mlive\x1b[m")
	send("r")
	expect("Shift+← returns to Shipit")
	send("done\r")
	expect("Codex session ended")
	sessionOK(t, os.Remove(freshRollout))
	send("q")
	wait(0)

	after := successJSON[tracking.Task](t, f, append([]string{"task", "get", "--task-id", string(task.ID)}, scope...)...)
	if !reflect.DeepEqual(task, after) {
		t.Fatalf("conversations changed the task: before %+v after %+v", task, after)
	}
	status := successJSON[tracking.NativeStatus](t, f, "session", "status", "--project-id", string(owner.ID), string(task.ID))
	if status.Last != nil || len(status.Candidates) != 0 {
		t.Fatalf("conversations recorded a native session: %+v", status)
	}

	// A phase may change while a resume review is open. The old review
	// cannot start a session with stale launch settings or a stale label.
	cmd = f.command(t)
	cmd.Dir = repo
	cmd.Env = append(cmd.Env, "PATH="+bin)
	expect, send, _, wait = runOverviewTTY(t, cmd)
	expect("Broken login")
	send("\r")
	expect("none running")
	send("v")
	expect("Recorded Claude title")
	send("\r")
	expect("Resume Claude conversation")
	moved := successJSON[struct{ Task tracking.Task }](t, f, "task", "move", "--project-id", string(owner.ID),
		"--task-id", string(task.ID), "--revision", "1", "--actor", "fixture", "--phase", "build", "--status", "queued")
	if moved.Task.Phase != tracking.PhaseBuild {
		t.Fatalf("fixture did not move the card: %+v", moved.Task)
	}
	send("\r")
	expect("Review the resume again.")
	if got := listed(); got != "" {
		t.Fatalf("stale resume launched: %q", got)
	}
	send("q")
	wait(0)
}
