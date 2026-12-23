package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

// ownedHarness says whose it is, records the directory and the environment
// its session started with and waits for a line. Capability probes record
// nothing. It never calls a model.
const ownedHarness = `#!/bin/sh
case "$1" in
--version|--help) exit 0;;
-c) [ "$3" = features ] && exit 0;;
esac
{ pwd -P; printf '%s\n' "$PWD" "${TASK76_SHELL-unset}" "${SHIPIT_FLOW_CREDENTIAL-unset}" "${SHIPIT_BUILD_TOKEN_FIXTURE-unset}" \
	"${SHIPIT_RUNTIME_DIR-unset}" "${CLAUDE_CODE_DISABLE_AGENT_VIEW-}"; } > "$0.log"
[ -t 0 ] && echo "FIXTURE HARNESS ${0##*/} OWNER on a terminal"
read line
exit 0
`

// The daemon starts the background session of a dispatch and of a resume,
// with its own environment, keeps a record of it and ends it. The session
// outlives the overview and the daemon. tmux must be installed: the
// devcontainer pins it.
func TestDispatchSessionsBelongToTheDaemon(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("tmux must be on PATH for the background session tests: %v", err)
	}
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	root, err := filepath.EvalSymlinks(repo)
	sessionOK(t, err)
	// The daemon and the overview have different harnesses on PATH: only
	// the daemon's may run.
	harness := func(owner string) map[string]string {
		script := strings.Replace(ownedHarness, "OWNER", owner, 1)
		return map[string]string{"claude": script, "codex": script}
	}
	daemonBin := dispatchPath(t, f, "daemon-bin", harness("of the daemon"))
	overviewBin := dispatchPath(t, f, "overview-bin", harness("of the overview"))
	for _, bin := range []string{daemonBin, overviewBin} {
		sessionOK(t, os.Symlink(tmux, filepath.Join(bin, "tmux")))
	}
	socket := filepath.Join(f.run, "tmux.sock")
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })
	listed := func() string {
		t.Helper()
		out, _ := exec.Command(tmux, "-S", socket, "list-sessions", "-F", "#{session_name} #{@shipit-kind}").Output()
		return string(out)
	}
	// The daemon is started from another directory, by a shell that has a
	// marker variable and, as an agent session would, a run credential.
	startDaemon := func() {
		t.Helper()
		cmd := f.command(t, "daemon")
		cmd.Dir = f.root
		cmd.Env = append(cmd.Env, "PATH="+daemonBin, "TASK76_SHELL=the daemon's shell", daemon.FlowLeaseEnv+"=run-credential",
			"SHIPIT_BUILD_TOKEN_FIXTURE=build-secret")
		startCLIDaemon(t, cmd, f.run)
	}
	kill := func() {
		t.Helper()
		if got := f.call(t, "daemon", "kill"); got.code != 0 || !strings.HasPrefix(got.out, "Stopped the Shipit daemon") {
			t.Fatalf("daemon kill: %#v", got)
		}
	}
	startDaemon()
	onboard := f.command(t, append([]string{"init", "--name", "Owned Sessions"}, prepareOnboardingSkills(t, f)...)...)
	onboard.Dir = repo
	if got := runCommand(t, onboard); got.code != 0 {
		t.Fatalf("onboarding: %#v", got)
	}
	scope := []string{"--project-id", string(owner.ID)}
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Broken login"}, scope...)...)
	client := daemon.Client{RuntimeDir: f.run}
	before, err := client.GetProjectExecution(t.Context(), owner.ID)
	sessionOK(t, err)
	records := func() []tracking.DispatchSession {
		t.Helper()
		got, err := client.DispatchSessions(t.Context(), owner.ID, task.ID)
		sessionOK(t, err)
		return got.Sessions
	}
	overview := func() (func(...string), func(string), func(int)) {
		t.Helper()
		cmd := f.command(t)
		cmd.Dir = repo
		cmd.Env = append(cmd.Env, "PATH="+overviewBin, "TASK76_SHELL=the overview's shell")
		expect, send, _, wait := runOverviewTTYOrdered(t, cmd)
		return expect, send, wait
	}
	leave := func(send func(string)) {
		t.Helper()
		time.Sleep(500 * time.Millisecond)
		send("\x1b[1;2D")
	}
	name := "shipit-" + string(task.ID)[:8] + "-claude-1"

	expect, send, wait := overview()
	expect(" in Claude")
	send("s")
	expect("Run shipit-investigate in Claude")
	send("\r")
	expect("FIXTURE HARNESS claude of the daemon on a terminal")
	// The harness has the daemon's environment without the run credential
	// or a secret the daemon holds for itself, with the runtime directory a
	// shipit command inside the session needs, and its own directory, not
	// the daemon's.
	log, err := os.ReadFile(filepath.Join(daemonBin, "claude.log"))
	sessionOK(t, err)
	if want := root + "\n" + root + "\nthe daemon's shell\nunset\nunset\n" + f.run + "\n1\n"; string(log) != want {
		t.Fatalf("session started with %q, want %q", log, want)
	}
	if _, err := os.Stat(filepath.Join(overviewBin, "claude.log")); !os.IsNotExist(err) {
		t.Fatalf("the overview's harness ran: %v", err)
	}
	// Nor does the tmux server the daemon started hold them for its panes.
	global, err := exec.Command(tmux, "-S", socket, "show-environment", "-g").Output()
	sessionOK(t, err)
	if strings.Contains(string(global), "SHIPIT_BUILD_TOKEN") || strings.Contains(string(global), daemon.FlowLeaseEnv) ||
		!strings.Contains(string(global), "SHIPIT_RUNTIME_DIR="+f.run+"\n") || !strings.Contains(string(global), "TASK76_SHELL=the daemon's shell\n") {
		t.Fatalf("the tmux server's global environment:\n%s", global)
	}
	leave(send)
	expect("Claude is still running · ⏎ or r to return")
	// The daemon recorded the session it started.
	got := records()
	if len(got) != 1 {
		t.Fatalf("records: %+v", got)
	}
	first := got[0]
	if want := (tracking.DispatchSession{ID: first.ID, Session: name, ProjectID: owner.ID, TaskID: task.ID, Harness: "claude",
		Kind: tracking.DispatchKindDispatch, Phase: tracking.PhaseBacklog, Skill: "shipit-investigate", DispatchToken: first.DispatchToken,
		Dir: root, ServerPID: first.ServerPID, StartedAt: first.StartedAt}); first != want || first.DispatchToken == "" || first.ServerPID <= 0 ||
		time.Since(first.StartedAt) > time.Minute {
		t.Fatalf("record %+v, want %+v", first, want)
	}
	token, err := exec.Command(tmux, "-S", socket, "list-sessions", "-F", "#{@shipit-dispatch-token}").Output()
	sessionOK(t, err)
	if strings.TrimSpace(string(token)) != first.DispatchToken {
		t.Fatalf("label token %q, record token %q", token, first.DispatchToken)
	}
	// The session outlives the overview and the daemon, which does not
	// count it as a run in progress.
	send("q")
	wait(0)
	process := successJSON[daemon.Process](t, f, "daemon", "ps")
	if process.ActiveRuns != 0 || process.ManagedSessions != 0 {
		t.Fatalf("a dispatch session counted as a daemon run: %+v", process)
	}
	kill()
	if got := listed(); got != name+" shipit-investigate\n" {
		t.Fatalf("sessions after the daemon stopped: %q", got)
	}

	// Another daemon finds it live: attachable from the overview and ended
	// through the daemon.
	startDaemon()
	if got := records(); len(got) != 1 || got[0] != first {
		t.Fatalf("records after the restart: %+v", got)
	}
	expect, send, wait = overview()
	expect("● Claude")
	send("\r")
	expect("Claude · running · started")
	send("r")
	expect("Shift+← returns to Shipit")
	leave(send)
	expect("Claude is still running")
	send("x")
	expect("End Claude session started")
	send("y")
	expect("session ended")
	if got := listed(); got != "" {
		t.Fatalf("ended session listed: %q", got)
	}
	if got := records(); len(got) != 1 || got[0].End != tracking.DispatchEndOverview || got[0].EndedAt.Before(first.StartedAt) {
		t.Fatalf("record after x: %+v", got)
	}

	// A harness that exits on its own is observed by the watching daemon.
	send("c")
	expect("Prompt for Claude")
	send("Why does it fail?\r")
	expect(" launch ")
	send("\r")
	expect("FIXTURE HARNESS claude of the daemon on a terminal")
	send("done\r")
	expect("Claude session ended")
	deadline := time.Now().Add(10 * time.Second)
	for {
		got = records()
		if len(got) == 2 && got[0].End == tracking.DispatchEndExited && got[0].Skill == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the exit was not observed: %+v", got)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// A session that ends while no daemon runs was not observed.
	send("s")
	expect("Run shipit-investigate in Claude")
	send("\r")
	expect("FIXTURE HARNESS claude of the daemon on a terminal")
	leave(send)
	expect("Claude is still running")
	// The review of a custom prompt is open when the daemon goes away.
	send("c")
	expect("Prompt for Claude")
	send("Is anyone there?\r")
	expect(" launch ")
	kill()
	if got := listed(); got != name+" shipit-investigate\n" {
		t.Fatalf("sessions after the second stop: %q", got)
	}
	sessionOK(t, os.Remove(filepath.Join(daemonBin, "claude.log")))
	// Without a daemon the dispatch says so and starts nothing itself.
	send("\r")
	expect("The Shipit daemon is not answering, so Claude was not started.")
	if got := listed(); got != name+" shipit-investigate\n" {
		t.Fatalf("sessions after a dispatch without a daemon: %q", got)
	}
	for _, bin := range []string{daemonBin, overviewBin} {
		if _, err := os.Stat(filepath.Join(bin, "claude.log")); !os.IsNotExist(err) {
			t.Fatalf("a harness ran without a daemon: %v", err)
		}
	}
	send("\x1b")
	expect("● Claude")
	send("q")
	wait(0)
	sessionOK(t, exec.Command(tmux, "-S", socket, "kill-session", "-t", "="+name).Run())
	startDaemon()
	deadline = time.Now().Add(10 * time.Second)
	for {
		got = records()
		if len(got) == 3 && got[0].End == tracking.DispatchEndUnobserved {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the unobserved end was not recorded: %+v", got)
		}
		time.Sleep(100 * time.Millisecond)
	}

	after := successJSON[tracking.Task](t, f, append([]string{"task", "get", "--task-id", string(task.ID)}, scope...)...)
	if !reflect.DeepEqual(task, after) {
		t.Fatalf("sessions changed the task: before %+v after %+v", task, after)
	}
	status := successJSON[tracking.NativeStatus](t, f, "session", "status", "--project-id", string(owner.ID), string(task.ID))
	if status.Last != nil || len(status.Candidates) != 0 {
		t.Fatalf("sessions recorded a native session: %+v", status)
	}
	if execution, err := client.GetProjectExecution(t.Context(), owner.ID); err != nil || execution != before {
		t.Fatalf("dispatch sessions changed execution: %+v, %v, before %+v", execution, err, before)
	}
	kill()
}

// The overview's background host asks the daemon to start and to end a
// session, never tmux, and says why the daemon started none.
func TestOverviewAsksTheDaemonForBackgroundSessions(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("tmux must be on PATH for the background session tests: %v", err)
	}
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	root, err := filepath.EvalSymlinks(repo)
	sessionOK(t, err)
	script := strings.Replace(ownedHarness, "OWNER", "of the daemon", 1)
	daemonBin := dispatchPath(t, f, "daemon-bin", map[string]string{"claude": script, "codex": script})
	sessionOK(t, os.Symlink(tmux, filepath.Join(daemonBin, "tmux")))
	socket := filepath.Join(f.run, "tmux.sock")
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })
	server := f.command(t, "daemon")
	server.Env = append(server.Env, "PATH="+daemonBin)
	stop := startCLIDaemon(t, server, f.run)
	onboard := f.command(t, append([]string{"init", "--name", "Asked Sessions"}, prepareOnboardingSkills(t, f)...)...)
	onboard.Dir = repo
	if got := runCommand(t, onboard); got.code != 0 {
		t.Fatalf("onboarding: %#v", got)
	}
	task := successJSON[tracking.Task](t, f, "task", "create", "--title", "Broken login", "--project-id", string(owner.ID))
	client := daemon.Client{RuntimeDir: f.run}
	host := daemonHost{sessionhost.NewTmux(f.run, nil), client}
	// This process has Git on PATH and neither a harness nor tmux: the
	// daemon has both.
	t.Setenv("PATH", dispatchPath(t, f, "overview-bin", nil))

	if _, err := host.Start(t.Context(), sessionhost.Spec{}); !errors.Is(err, sessionhost.ErrUnavailable) {
		t.Fatalf("the overview's host started a session: %v", err)
	}
	if err := host.Kill(t.Context(), "shipit-00000000-claude-1"); !errors.Is(err, sessionhost.ErrNotFound) {
		t.Fatalf("ending a session that is not running: %v", err)
	}
	if err := host.Kill(t.Context(), "another session"); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("ending a name Shipit never gives: %v", err)
	}

	// The daemon starts the session; without tmux this process cannot
	// show it, and says so.
	var known problem
	token := "11111111-1111-4111-8111-111111111111"
	request := overview.Dispatch{ProjectID: owner.ID, TaskID: task.ID, Harness: overview.Claude, Prompt: "Look at the login", Dir: homeDir(root),
		Phase: tracking.PhaseBacklog, Token: token}
	started, ending, err := runDispatch(t.Context(), client, config.Config{}, host, &codexKeys{}, request, "")
	name := "shipit-" + string(task.ID)[:8] + "-claude-1"
	if !errors.As(err, &known) || known != sessionAttach || ending != sessionhost.Exited || started.ID != name || started.Dir != root ||
		started.Labels != (sessionhost.Labels{Project: string(owner.ID), Task: string(task.ID), Harness: "claude", Kind: "custom",
			Phase: "backlog", Conversation: started.Labels.Conversation, DispatchToken: token}) {
		t.Fatalf("dispatch through the daemon: %+v, %v, %v", started, ending, err)
	}
	conversation := "22222222-2222-4222-8222-222222222222"
	reopen := overview.Reopen{ProjectID: owner.ID, TaskID: task.ID, Phase: tracking.PhaseBacklog,
		Conversation: conversations.Conversation{Harness: "codex", ID: conversation, Dir: root}}
	resumed, _, err := runReopen(t.Context(), client, config.Config{}, host, &codexKeys{}, reopen)
	if !errors.As(err, &known) || known != sessionAttach || resumed.Labels.Kind != "resume" || resumed.Labels.Conversation != conversation ||
		resumed.ID != "shipit-"+string(task.ID)[:8]+"-codex-1" {
		t.Fatalf("resume through the daemon: %+v, %v", resumed, err)
	}
	// A phase skill names the session.
	skilled, err := host.client.StartDispatchSession(t.Context(), daemon.DispatchRequest{ProjectID: owner.ID, TaskID: task.ID, Harness: "claude",
		Kind: tracking.DispatchKindDispatch, Phase: tracking.PhaseBacklog, Skill: "shipit-investigate", Prompt: "/shipit-investigate", Dir: root,
		DispatchToken: token})
	sessionOK(t, err)
	listed, err := client.DispatchSessions(t.Context(), owner.ID, task.ID)
	sessionOK(t, err)
	if len(listed.Sessions) != 3 || listed.Sessions[0] != skilled || listed.Sessions[1].Session != resumed.ID || listed.Sessions[2].Session != name {
		t.Fatalf("records: %+v", listed.Sessions)
	}
	// The daemon refuses a resume whose reviewed phase is not the task's.
	reopen.Phase = tracking.PhaseBuild
	if _, _, err := runReopen(t.Context(), client, config.Config{}, host, &codexKeys{}, reopen); !errors.As(err, &known) || known != reopenPhase {
		t.Fatalf("resume in another phase: %v", err)
	}
	// Ending goes through the daemon, which closes the record.
	sessionOK(t, host.Kill(t.Context(), name))
	listed, err = client.DispatchSessions(t.Context(), owner.ID, task.ID)
	sessionOK(t, err)
	if listed.Sessions[2].End != tracking.DispatchEndOverview {
		t.Fatalf("record after the end: %+v", listed.Sessions[2])
	}

	// Without tmux the overview starts the session itself, as before, and
	// keeps its own checks: the harness on its PATH, the reviewed phase and
	// a host that cannot start.
	foreground := &recordingHost{}
	reopen.Phase = tracking.PhaseBacklog
	if _, _, err := runReopen(t.Context(), client, config.Config{}, foreground, &codexKeys{}, reopen); !errors.As(err, &known) ||
		known.Code != "dispatch_cli" || known.Message != "Codex is not on PATH. Install it or add it to PATH, then try again." {
		t.Fatalf("foreground resume without the harness: %v", err)
	}
	t.Setenv("PATH", dispatchPath(t, f, "foreground-bin", map[string]string{"claude": conversationHarness, "codex": conversationHarness}))
	reopen.Phase = tracking.PhaseBuild
	if _, _, err := runReopen(t.Context(), client, config.Config{}, foreground, &codexKeys{}, reopen); !errors.As(err, &known) || known != reopenPhase {
		t.Fatalf("foreground resume in another phase: %v", err)
	}
	if _, _, err := runDispatch(t.Context(), client, config.Config{}, foreground, &codexKeys{}, request, ""); err != nil {
		t.Fatal(err)
	}
	if spec := foreground.specs[len(foreground.specs)-1]; len(foreground.specs) != 1 || !slices.Contains(spec.Argv, "--session-id") ||
		spec.Labels.Conversation == "" || !slices.Contains(spec.Argv, spec.Labels.Conversation) {
		t.Fatalf("foreground dispatch: %+v", foreground.specs)
	}
	if _, _, err := runDispatch(t.Context(), client, config.Config{}, refusingHost{foreground}, &codexKeys{}, request, ""); !errors.As(err, &known) ||
		known.Code != "dispatch_start" || known.Message != "Shipit could not start a session for Claude. Check tmux and try again." {
		t.Fatalf("a host that cannot start: %v", err)
	}
	listed, err = client.DispatchSessions(t.Context(), owner.ID, task.ID)
	sessionOK(t, err)
	if len(listed.Sessions) != 3 {
		t.Fatalf("a foreground session was recorded: %+v", listed.Sessions)
	}

	// Without a daemon nothing is started, by a skill dispatch or another,
	// from the project's worktree as from elsewhere.
	stop(syscall.SIGTERM)
	if _, _, err := runDispatch(t.Context(), client, config.Config{}, host, &codexKeys{}, request, ""); !errors.As(err, &known) ||
		known.Code != "dispatch_worktree" || !strings.HasSuffix(known.Message, "Check that the daemon is running.") {
		t.Fatalf("dispatch from elsewhere without a daemon: %v", err)
	}
	t.Chdir(repo)
	absent := problem{"dispatch_daemon", "The Shipit daemon is not answering, so Claude was not started. Quit and run shipit to start the daemon.", 3}
	if _, _, err := runDispatch(t.Context(), client, config.Config{}, host, &codexKeys{}, request, ""); !errors.As(err, &known) || known != absent {
		t.Fatalf("dispatch without a daemon: %v", err)
	}
	request.Skill, request.SkillDigest = "shipit-investigate", "digest"
	if _, _, err := runDispatch(t.Context(), client, config.Config{}, host, &codexKeys{}, request, ""); !errors.As(err, &known) || known != absent {
		t.Fatalf("skill dispatch without a daemon: %v", err)
	}
	if err := host.Kill(t.Context(), resumed.ID); !errors.Is(err, daemon.ErrUnavailable) {
		t.Fatalf("ending without a daemon: %v", err)
	}
	out, err := exec.Command(tmux, "-S", socket, "list-sessions", "-F", "#{session_name}").Output()
	sessionOK(t, err)
	if string(out) != resumed.ID+"\n"+skilled.Session+"\n" && string(out) != skilled.Session+"\n"+resumed.ID+"\n" {
		t.Fatalf("sessions without a daemon: %q", out)
	}

	// Each refusal of the daemon is said in the person's terms.
	for _, tt := range []struct {
		err    error
		resume bool
		code   string
		text   string
	}{
		{daemon.ErrDispatchDirectory, false, "dispatch_worktree", "The project's directory is no longer a worktree of this project. Review the dispatch again."},
		{daemon.ErrDispatchDirectory, true, "reopen_worktree", "The conversation's directory is no longer a worktree of this project, so Shipit will not resume it there."},
		{daemon.ErrDispatchHarness, false, "dispatch_cli", "Codex is not on PATH for the Shipit daemon. Add it to PATH in the shell that starts the daemon, " +
			"run shipit daemon kill and then shipit, and try again."},
		{daemon.ErrDispatchLaunch, false, "launch_directory", "An extra directory configured for Codex is missing or not a directory. " +
			"Restore it, or change it with shipit project launch set or unset."},
		{tracking.ErrConflict, true, "reopen_phase", "Shipit could not verify the reviewed phase. Review the resume again."},
		{tracking.ErrNotFound, false, "dispatch_task", "The task no longer exists, so Codex was not started."},
		{daemon.ErrUncertainWrite, false, "dispatch_daemon", "The Shipit daemon stopped answering while it was starting Codex. If its session is listed, return to it with r."},
		{daemon.ErrUnavailable, true, "dispatch_daemon", "The Shipit daemon is not answering, so Codex was not started. Quit and run shipit to start the daemon."},
		{daemon.ErrDispatchHost, false, "dispatch_start", "Shipit could not start a session for Codex. Check tmux and try again."},
		{daemon.ErrDispatchTmux, false, "dispatch_tmux", "tmux 3 or later is missing or unusable for the Shipit daemon. Add it to PATH in the shell that " +
			"starts the daemon, run shipit daemon kill and then shipit, and try again."},
		{daemon.ErrDispatchPrompt, false, "dispatch_prompt", "The prompt for Codex is longer than 96 KiB, the most a session can start with. " +
			"Shorten the task's title or the prompt and try again."},
		{daemon.ErrDispatchBusy, false, "dispatch_busy", "The Shipit daemon is busy starting or ending other sessions, so Codex was not started. Try again in a moment."},
		{tracking.ErrInvalid, false, "dispatch_request", "The Shipit daemon refused the request to start Codex as invalid. Review it again. " +
			"If it happens again, the overview and the daemon may be different versions: quit, run shipit daemon kill and then shipit."},
		{daemon.ErrProtocol, false, "dispatch_failed", "The Shipit daemon could not start a session for Codex and reported an error of its own. Try again."},
	} {
		got := dispatchRefusal(tt.err, "Codex", tt.resume)
		if got.Code != tt.code || got.Message != tt.text {
			t.Errorf("refusal of %v: %+v", tt.err, got)
		}
		// Only a tmux that failed is blamed on tmux.
		if blamed := strings.Contains(got.Message, "tmux"); blamed != (errors.Is(tt.err, daemon.ErrDispatchHost)) {
			t.Errorf("refusal of %v names tmux: %+v", tt.err, got)
		}
	}
}

// directoryHarness records the Shipit directories its session was given
// and waits for a line. It never calls a model.
const directoryHarness = `#!/bin/sh
case "$1" in
--version|--help) exit 0;;
esac
printf '%s\n' "${SHIPIT_CONFIG_DIR-unset}" "${SHIPIT_DATA_DIR-unset}" "${SHIPIT_RUNTIME_DIR-unset}" > "$0.log"
echo "FIXTURE HARNESS on a terminal"
read line
exit 0
`

// ownedSessions is a daemon with tmux and a harness on its PATH, started
// with its directories as flags and no directory override in its
// environment, and a task of an onboarded project.
type ownedSessions struct {
	f       cliFixture
	tmux    string
	socket  string
	bin     string
	root    string
	client  daemon.Client
	request daemon.DispatchRequest
}

func newOwnedSessions(t *testing.T) (*ownedSessions, func()) {
	t.Helper()
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("tmux must be on PATH for the background session tests: %v", err)
	}
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	root, err := filepath.EvalSymlinks(repo)
	sessionOK(t, err)
	o := &ownedSessions{f: f, tmux: tmux, socket: filepath.Join(f.run, "tmux.sock"), root: root, client: daemon.Client{RuntimeDir: f.run}}
	o.bin = dispatchPath(t, f, "daemon-bin", map[string]string{"claude": directoryHarness})
	sessionOK(t, os.Symlink(tmux, filepath.Join(o.bin, "tmux")))
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", o.socket, "kill-server").Run() })
	start := func() {
		t.Helper()
		cmd := f.command(t, "--config-dir", f.config, "--data-dir", f.data, "--runtime-dir", f.run, "daemon")
		cmd.Env = append(slices.DeleteFunc(cmd.Env, func(entry string) bool {
			return strings.HasPrefix(entry, "SHIPIT_CONFIG_DIR=") || strings.HasPrefix(entry, "SHIPIT_DATA_DIR=") || strings.HasPrefix(entry, "SHIPIT_RUNTIME_DIR=")
		}), "PATH="+o.bin)
		startCLIDaemon(t, cmd, f.run)
	}
	start()
	onboard := f.command(t, append([]string{"init", "--name", "Owned Sessions"}, prepareOnboardingSkills(t, f)...)...)
	onboard.Dir = repo
	if got := runCommand(t, onboard); got.code != 0 {
		t.Fatalf("onboarding: %#v", got)
	}
	task := successJSON[tracking.Task](t, f, "task", "create", "--title", "Broken login", "--project-id", string(owner.ID))
	o.request = daemon.DispatchRequest{ProjectID: owner.ID, TaskID: task.ID, Harness: "claude", Kind: tracking.DispatchKindDispatch,
		Phase: tracking.PhaseBacklog, Prompt: "Look at the login", Dir: root, DispatchToken: "11111111-1111-4111-8111-111111111111"}
	return o, start
}

func (o *ownedSessions) live(t *testing.T) string {
	t.Helper()
	out, _ := exec.Command(o.tmux, "-S", o.socket, "list-sessions", "-F", "#{session_name}").Output()
	return string(out)
}

func (o *ownedSessions) records(t *testing.T) []tracking.DispatchSession {
	t.Helper()
	got, err := o.client.DispatchSessions(t.Context(), o.request.ProjectID, o.request.TaskID)
	sessionOK(t, err)
	return got.Sessions
}

// daemon kill --force ends the daemon and its runs, never a dispatch
// session: the session keeps running and can be attached to with no
// daemon, and its record is still open when the next daemon looks.
func TestDispatchSessionsSurviveAForcedKill(t *testing.T) {
	o, start := newOwnedSessions(t)
	record, err := o.client.StartDispatchSession(t.Context(), o.request)
	sessionOK(t, err)
	// A daemon started with flags gives the session its own directories,
	// so a shipit command inside it reaches this daemon and its stores.
	log := filepath.Join(o.bin, "claude.log")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if got, err := os.ReadFile(log); err == nil && string(got) == o.f.config+"\n"+o.f.data+"\n"+o.f.run+"\n" {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the session's directories: %q, %v", got, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	forced := successJSON[observedKill](t, o.f, "daemon", "kill", "--force")
	if forced.Status != "stopped" || forced.InterruptedRuns != 0 || forced.PID <= 0 {
		t.Fatalf("forced kill: %+v", forced)
	}
	noFixtureDaemon(t, o.f)
	if got := o.live(t); got != record.Session+"\n" {
		t.Fatalf("sessions after the forced kill: %q", got)
	}
	// With no daemon the session can be attached to and left.
	attach := exec.CommandContext(t.Context(), o.tmux, "-u", "-S", o.socket, "attach-session", "-t", "="+record.Session)
	attach.Env = append(os.Environ(), "PATH="+o.bin)
	expect, send, _, wait := runOverviewTTYOrdered(t, attach)
	expect("FIXTURE HARNESS on a terminal")
	expect("returns to Shipit")
	time.Sleep(500 * time.Millisecond)
	send("\x1b[1;2D")
	wait(0)
	if got := o.live(t); got != record.Session+"\n" {
		t.Fatalf("sessions after the attach: %q", got)
	}
	// The next daemon finds the record as the kill left it, open, and the
	// session live; when the session then ends it observes that.
	start()
	if got := o.records(t); len(got) != 1 || got[0] != record {
		t.Fatalf("the record after the forced kill: %+v", got)
	}
	time.Sleep(2500 * time.Millisecond)
	if got := o.records(t); len(got) != 1 || got[0] != record {
		t.Fatalf("the record of a live session after the next daemon looked: %+v", got)
	}
	sessionOK(t, exec.Command(o.tmux, "-S", o.socket, "kill-session", "-t", "="+record.Session).Run())
	deadline = time.Now().Add(10 * time.Second)
	for {
		got := o.records(t)
		if len(got) == 1 && got[0].End == tracking.DispatchEndExited {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the end was not observed: %+v", got)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// A tmux server that does not answer never keeps the daemon from its
// other work: daemon ps answers, an end comes back saying that tmux could
// not be asked, the record stays open and daemon kill stops the daemon.
func TestDaemonServesWhileTmuxDoesNotAnswer(t *testing.T) {
	o, _ := newOwnedSessions(t)
	record, err := o.client.StartDispatchSession(t.Context(), o.request)
	sessionOK(t, err)
	if record.ServerPID <= 1 {
		t.Fatalf("the record does not name its tmux server: %+v", record)
	}
	sessionOK(t, syscall.Kill(record.ServerPID, syscall.SIGSTOP))
	t.Cleanup(func() { _ = syscall.Kill(record.ServerPID, syscall.SIGCONT) })
	ended := make(chan error, 1)
	go func() {
		_, err := o.client.EndDispatchSession(context.Background(), record.Session)
		ended <- err
	}()
	// The watch and the end are asking the stopped server.
	time.Sleep(2500 * time.Millisecond)
	for range 3 {
		if process := successJSON[daemon.Process](t, o.f, "daemon", "ps"); process.PID <= 0 || process.ActiveRuns != 0 {
			t.Fatalf("daemon ps while tmux does not answer: %+v", process)
		}
		if got := o.records(t); len(got) != 1 || got[0] != record {
			t.Fatalf("records while tmux does not answer: %+v", got)
		}
	}
	select {
	case err := <-ended:
		if !errors.Is(err, daemon.ErrDispatchHost) {
			t.Fatalf("an end while tmux does not answer: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("an end while tmux does not answer did not come back")
	}
	if got := o.records(t); len(got) != 1 || got[0] != record {
		t.Fatalf("the record after the end tmux did not answer: %+v", got)
	}
	// Another end is under way when the daemon is told to stop.
	go func() { _, _ = o.client.EndDispatchSession(context.Background(), record.Session) }()
	time.Sleep(200 * time.Millisecond)
	began := time.Now()
	if got := o.f.call(t, "daemon", "kill"); got.code != 0 || !strings.HasPrefix(got.out, "Stopped the Shipit daemon") {
		t.Fatalf("daemon kill while tmux does not answer: %#v", got)
	}
	if took := time.Since(began); took > 15*time.Second {
		t.Fatalf("daemon kill took %v", took)
	}
	noFixtureDaemon(t, o.f)
}

// refusingHost is a host that cannot start a session.
type refusingHost struct{ *recordingHost }

func (refusingHost) Start(context.Context, sessionhost.Spec) (sessionhost.Session, error) {
	return sessionhost.Session{}, sessionhost.ErrUnavailable
}
