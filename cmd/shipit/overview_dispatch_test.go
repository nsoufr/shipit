package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/contribyard/shipit/internal/overview"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

// dispatchHarness records the working directory and the single prompt
// operand of each launch, proves it owns the terminal and exits with 3
// when told to fail. It never calls a model.
const dispatchHarness = `#!/bin/sh
{ pwd -P; printf '%s|%s' "$#" "$1"; } > "$0.log"
[ -t 0 ] && echo "FIXTURE HARNESS ${0##*/} on a terminal"
read line
[ "$line" = fail ] && exit 3
exit 0
`

func dispatchPath(t *testing.T, f cliFixture, name string, scripts map[string]string) string {
	t.Helper()
	dir := filepath.Join(f.root, name)
	sessionOK(t, os.Mkdir(dir, 0700))
	git, err := exec.LookPath("git")
	sessionOK(t, err)
	sessionOK(t, os.Symlink(git, filepath.Join(dir, "git")))
	for file, script := range scripts {
		sessionOK(t, os.WriteFile(filepath.Join(dir, file), []byte(script), 0700))
	}
	return dir
}

func TestOverviewDispatchCLISmoke(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	root, err := filepath.EvalSymlinks(repo)
	sessionOK(t, err)
	sessionOK(t, os.MkdirAll(f.config, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"),
		[]byte(`{"version":1,"roles":{"investigate":{"harness":"codex"},"qa":{"harness":"claude-code"}}}`), 0600))
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	scope := []string{"--project-id", string(owner.ID)}
	successJSON[tracking.Project](t, f, append([]string{"project", "create", "--name", "Dispatch Fixture"}, scope...)...)
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Broken login"}, scope...)...)
	bin := dispatchPath(t, f, "harness-bin", map[string]string{"claude": dispatchHarness, "codex": dispatchHarness})
	// Installed skills run by name.
	successJSON[skillsSyncResult](t, f, syncSkillArgs(t, f)...)
	launched := func(name string) (string, string) {
		t.Helper()
		log, err := os.ReadFile(filepath.Join(bin, name+".log"))
		sessionOK(t, err)
		dir, args, _ := strings.Cut(string(log), "\n")
		return dir, args
	}
	brief := "Shipit task " + string(task.ID) + " in project " + string(owner.ID) + " (backlog, revision 1): Broken login"

	cmd := f.command(t)
	cmd.Dir = repo
	cmd.Env = append(cmd.Env, "PATH="+bin)
	expect, send, _, wait := runOverviewTTY(t, cmd)
	// The configured investigate role makes Codex the Backlog default.
	expect(" Run shipit-investigate   ")
	send("s")
	expect("Run shipit-investigate in Codex")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	send("done\r")
	expect("Codex session ended")
	if dir, args := launched("codex"); dir != root || args != "1|$shipit-investigate "+brief {
		t.Fatalf("codex launched in %q with %q", dir, args)
	}
	// A custom prompt, switched to Claude in review, fails with status 3.
	expect("Send a custom prompt")
	send("c")
	expect("Prompt for Codex")
	send("Why does it fail?\r")
	expect(" launch ")
	send("h")
	// The renderer redraws only the changed cells of "Codex" to "Claude".
	expect("laude here in the project worktree")
	send("\r")
	expect("FIXTURE HARNESS claude on a terminal")
	send("fail\r")
	expect("Claude exited with status 3.")
	if dir, args := launched("claude"); dir != root || args != "1|"+brief+"\n\nWhy does it fail?" {
		t.Fatalf("claude launched in %q with %q", dir, args)
	}
	// Ctrl-C reaches the harness, not the overview.
	expect("Run skill  ")
	send("s")
	expect("Run shipit-investigate in Claude")
	send("\r")
	expect("FIXTURE HARNESS claude on a terminal")
	send("\x03")
	expect("Claude was stopped by a signal.")
	send("q")
	wait(0)

	// Without the harness on PATH the overview says so before any review;
	// one that is on PATH but cannot start is reported after the launch.
	broken := dispatchPath(t, f, "broken-bin", map[string]string{"claude": "#!/nonexistent/interpreter\n"})
	cmd = f.command(t)
	cmd.Dir = repo
	cmd.Env = append(cmd.Env, "PATH="+broken)
	expect, send, _, wait = runOverviewTTY(t, cmd)
	expect("✕ Codex is not on PATH. Install it or add it to PATH, or press h to switch.")
	send("s")
	expect("Dispatch → Codex · unavailable")
	expect("Codex is not on PATH.")
	send("h")
	// The renderer redraws only the changed cells of the panel.
	expect("Send a custom prompt")
	send("s")
	expect("Run shipit-investigate in Claude")
	send("\r")
	expect("Claude could not start.")
	send("q")
	wait(0)

	// A phase skill that is not installed for the harness is sent inline,
	// as its full bundled text.
	sessionOK(t, os.RemoveAll(filepath.Join(f.root, "skills", "codex", "shipit-investigate")))
	cmd = f.command(t)
	cmd.Dir = repo
	cmd.Env = append(cmd.Env, "PATH="+bin)
	expect, send, _, wait = runOverviewTTY(t, cmd)
	expect(" Run shipit-investigate (inline)   ")
	send("s")
	expect("Run shipit-investigate in Codex (sent inline)")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	send("done\r")
	expect("Codex session ended")
	_, body, err := skills.Instructions("shipit-investigate")
	sessionOK(t, err)
	inline := "1|Shipit sent the shipit-investigate skill inline because it is not installed in Codex."
	if _, args := launched("codex"); !strings.HasPrefix(args, inline) || !strings.HasSuffix(args, body+"\n</shipit-skill>\n\n"+brief) {
		t.Fatalf("inline codex prompt %q", args)
	}
	send("q")
	wait(0)

	// Outside the project's worktree there is nowhere to run it, and the
	// overview says so up front.
	cmd = f.command(t)
	cmd.Env = append(cmd.Env, "PATH="+bin)
	expect, send, _, wait = runOverviewTTY(t, cmd)
	expect("Dispatch Fixture")
	send("\r")
	expect("✕ Start shipit from this project's Git worktree to dispatch.")
	send("s")
	expect("Dispatch → Codex · unavailable")
	expect("Start shipit from this project's Git")
	send("q")
	wait(0)

	after := successJSON[tracking.Task](t, f, append([]string{"task", "get", "--task-id", string(task.ID)}, scope...)...)
	if !reflect.DeepEqual(task, after) {
		t.Fatalf("dispatch changed the task: before %+v after %+v", task, after)
	}
	status := successJSON[tracking.NativeStatus](t, f, "session", "status", "--project-id", string(owner.ID), string(task.ID))
	if status.Last != nil || len(status.Candidates) != 0 {
		t.Fatalf("dispatch recorded a native session: %+v", status)
	}
}

// The launch re-checks what the overview checked up front: a harness that
// left PATH since, or a request for another project, never starts.
func TestRunDispatchRechecksWorktreeAndPath(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	t.Chdir(repo)
	t.Setenv("PATH", dispatchPath(t, f, "git-only-bin", nil))
	request := overview.Dispatch{ProjectID: owner.ID, TaskID: "task", Harness: overview.Claude, Prompt: "/shipit-investigate brief"}
	var known problem
	if err := runDispatch(t.Context(), request); !errors.As(err, &known) || known.Code != "dispatch_cli" {
		t.Fatalf("missing harness: %v", err)
	}
	request.ProjectID = project.ID(strings.Repeat("f", 64))
	if err := runDispatch(t.Context(), request); !errors.As(err, &known) || known.Code != "dispatch_worktree" {
		t.Fatalf("another project: %v", err)
	}
}
