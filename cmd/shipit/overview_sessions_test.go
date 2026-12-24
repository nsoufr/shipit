package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// Dispatched harnesses keep running in background sessions on Shipit's own
// tmux server in the runtime directory. The daemon starts and ends them and
// keeps a record of each; the person detaches and returns. tmux must be
// installed: the devcontainer pins it.
func TestOverviewBackgroundSessionsCLISmoke(t *testing.T) {
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		t.Fatalf("tmux must be on PATH for the background session tests: %v", err)
	}
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	bin := dispatchPath(t, f, "harness-bin", map[string]string{"claude": dispatchHarness, "codex": dispatchHarness})
	link := filepath.Join(bin, "tmux")
	sessionOK(t, os.Symlink(tmux, link))
	// The daemon starts the sessions, so the harnesses and tmux are on its
	// PATH, as they are in the shell that starts it.
	server := f.command(t, "daemon")
	server.Env = append(server.Env, "PATH="+bin)
	stop := startCLIDaemon(t, server, f.run)
	defer stop(syscall.SIGTERM)
	onboard := f.command(t, append([]string{"init", "--name", "Sessions Fixture"}, prepareOnboardingSkills(t, f)...)...)
	onboard.Dir = repo
	if got := runCommand(t, onboard); got.code != 0 {
		t.Fatalf("onboarding: %#v", got)
	}
	scope := []string{"--project-id", string(owner.ID)}
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Broken login"}, scope...)...)
	socket := filepath.Join(f.run, "tmux.sock")
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", socket, "kill-server").Run() })
	listed := func() string {
		t.Helper()
		out, _ := exec.Command(tmux, "-S", socket, "list-sessions", "-F", "#{session_name} #{@shipit-task} #{@shipit-kind} #{@shipit-phase}").Output()
		return string(out)
	}

	cmd := f.command(t)
	cmd.Dir = repo
	// The person's own tmux session is never joined.
	cmd.Env = append(cmd.Env, "PATH="+bin, "TMUX=/nonexistent/persons-tmux,1,0")
	expect, send, resize, wait := runOverviewTTYOrdered(t, cmd)
	// The prefix and d are typed as a person would, once the tmux client has
	// settled after its terminal queries, which this pty never answers.
	detach := func() {
		t.Helper()
		time.Sleep(500 * time.Millisecond)
		send("\x02")
		time.Sleep(100 * time.Millisecond)
		send("d")
	}
	expect(" in Claude")
	send("s")
	expect("Run shipit-investigate in Claude")
	send("\r")
	expect("FIXTURE HARNESS claude on a terminal")
	expect("Shift+← returns to Shipit")
	// Claude runs in the session with its agent view off.
	if log, err := os.ReadFile(filepath.Join(bin, "claude.log")); err != nil || !strings.Contains(string(log), "\n1||\n1|/shipit-investigate ") {
		t.Fatalf("claude launched with %q: %v", log, err)
	}
	// Shift+Left returns to the task and leaves the harness running.
	time.Sleep(500 * time.Millisecond)
	send("\x1b[1;2D")
	expect("Claude is still running · ⏎ or r to return")
	expect("Claude · running · started")
	name := "shipit-" + string(task.ID)[:8] + "-claude-1"
	if got := listed(); got != name+" "+string(task.ID)+" shipit-investigate backlog\n" {
		t.Fatalf("sessions on Shipit's server: %q", got)
	}
	// The single-column sidebar retains the same session number after resize.
	resize(30, 99)
	expect("Claude · running · started")
	send("1")
	expect("Shift+← returns to Shipit")
	detach()
	expect("Claude is still running")
	resize(30, 120)
	expect("Claude · running · started")
	// The board marks the task with its running harness.
	send("\x1b")
	expect("● Claude")
	send("\r")
	expect("Claude · running · started")
	// r returns from the task; the harness exits and its session ends.
	send("r")
	expect("Shift+← returns to Shipit")
	send("fail\r")
	expect("Claude session ended", "No recorded delivery evidence")
	if got := listed(); got != "" {
		t.Fatalf("ended session listed: %q", got)
	}

	// A custom prompt in Codex; Ctrl-C ends the harness and its session.
	send("h")
	// The renderer redraws only the changed cells of "Claude" to "Codex".
	expect("odex")
	send("c")
	expect("Prompt for Codex")
	send("Why does it fail?\r")
	expect(" launch ")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	send("\x03")
	expect("Codex session ended", "No recorded delivery evidence")
	log, err := os.ReadFile(filepath.Join(bin, "codex.log"))
	sessionOK(t, err)
	if want := "\n||tui.keymap.global.open_agents=[]\n1|Shipit task " + string(task.ID); !strings.Contains(string(log), want) ||
		!strings.HasSuffix(string(log), "\n\nWhy does it fail?") {
		t.Fatalf("codex launched with %q", log)
	}

	// Ending a running session asks first.
	send("s")
	expect("Run shipit-investigate in Codex")
	send("\r")
	expect("Shift+← returns to Shipit")
	detach()
	expect("Codex is still running")
	send("x")
	expect("End Codex session started just now")
	send("y")
	// The renderer can reuse the harness name from the previous line.
	expect("session ended")
	if got := listed(); got != "" {
		t.Fatalf("ended session listed: %q", got)
	}

	// Without tmux, returning and starting report why; with it back, the
	// session is still there to return to.
	send("s")
	expect("Run shipit-investigate in Codex")
	send("\r")
	expect("Shift+← returns to Shipit")
	detach()
	expect("Codex is still running")
	sessionOK(t, os.Remove(link))
	send("r")
	// The failure prints before the asynchronous reload can finish. Require
	// loaded task evidence after the failure, since a previous detail frame
	// can still be buffered in the terminal reader.
	expect("Shipit could not show the session. Check that tmux is on PATH.",
		"No recorded delivery evidence")
	send("s")
	expect("Run shipit-investigate in Codex")
	send("\r")
	// The daemon shares this test's PATH: it is the one without tmux.
	expect("tmux 3 or later is missing or unusable for the Shipit daemon.")
	sessionOK(t, os.Symlink(tmux, link))
	send("r")
	expect("Shift+← returns to Shipit")
	send("done\r")
	expect("Codex session ended")
	if got := listed(); got != "" {
		t.Fatalf("ended session listed: %q", got)
	}
	send("q")
	wait(0)

	// The launcher runs only an existing launch file.
	if got := runCommand(t, f.command(t, "session-exec", filepath.Join(f.root, "missing.json"))); got.code != 1 ||
		got.errOut != "shipit: the session could not start.\n" {
		t.Fatalf("missing launch file: %#v", got)
	}
	if got := runCommand(t, f.command(t, "session-exec")); got.code != 2 {
		t.Fatalf("launcher without a file: %#v", got)
	}

	after := successJSON[tracking.Task](t, f, append([]string{"task", "get", "--task-id", string(task.ID)}, scope...)...)
	if !reflect.DeepEqual(task, after) {
		t.Fatalf("sessions changed the task: before %+v after %+v", task, after)
	}
	status := successJSON[tracking.NativeStatus](t, f, "session", "status", "--project-id", string(owner.ID), string(task.ID))
	if status.Last != nil || len(status.Candidates) != 0 {
		t.Fatalf("sessions recorded a native session: %+v", status)
	}
	// The daemon kept a record of each session it started and of how it
	// ended: three harness exits and the one ended with x, newest first.
	deadline := time.Now().Add(10 * time.Second)
	for {
		listed, err := (daemon.Client{RuntimeDir: f.run}).DispatchSessions(t.Context(), owner.ID, task.ID)
		sessionOK(t, err)
		var ends, kinds []string
		for _, record := range listed.Sessions {
			ends, kinds = append(ends, record.End), append(kinds, record.Harness+" "+record.Skill)
		}
		if reflect.DeepEqual(ends, []string{"exited", "overview", "exited", "exited"}) &&
			reflect.DeepEqual(kinds, []string{"codex shipit-investigate", "codex shipit-investigate", "codex ", "claude shipit-investigate"}) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("dispatch records: %+v", listed.Sessions)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
