package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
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
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

// dispatchHarness records the working directory, Claude's agent view and
// background task variables, the Codex keymap override and the single
// prompt operand of each launch, proves it owns the terminal and exits with
// 3 when told to fail. Capability probes record nothing; the keymap probe
// fails while $0.refuses-keys exists. It never calls a model.
const dispatchHarness = `#!/bin/sh
case "$1" in
--version|--help) exit 0;;
-c) if [ "$3" = features ]; then [ -e "$0.refuses-keys" ] && exit 1; exit 0; fi
	keys="$2"; shift 2;;
esac
{ pwd -P; printf '%s|%s|%s\n' "${CLAUDE_CODE_DISABLE_AGENT_VIEW-}" "${CLAUDE_CODE_DISABLE_BACKGROUND_TASKS-}" "${keys-}"
  printf '%s|%s' "$#" "$*"; } > "$0.log"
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
	repo, linked := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	root, err := filepath.EvalSymlinks(repo)
	sessionOK(t, err)
	linkedRoot, err := filepath.EvalSymlinks(linked)
	sessionOK(t, err)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	scope := []string{"--project-id", string(owner.ID)}
	// shipit init registers the project and its repository.
	onboard := f.command(t, append([]string{"init", "--no-service", "--name", "Dispatch Fixture",
		"--global-role", "investigate=codex", "--global-role", "qa=claude-code"}, prepareOnboardingSkills(t, f)...)...)
	onboard.Dir = repo
	if got := runCommand(t, onboard); got.code != 0 {
		t.Fatalf("onboarding: %#v", got)
	}
	successJSON[launchResult](t, f, append([]string{"project", "launch", "set", "--harness", "codex", "--sandbox", "danger-full-access"}, scope...)...)
	task := successJSON[tracking.Task](t, f, append([]string{"task", "create", "--title", "Broken login"}, scope...)...)
	bin := dispatchPath(t, f, "harness-bin", map[string]string{"claude": dispatchHarness, "codex": dispatchHarness})
	// Installed skills run by name.
	// Every Claude launch has its agent view off and every Codex launch its
	// agents key unbound, unless Codex refuses the override.
	launched := func(name string) (string, string) {
		t.Helper()
		log, err := os.ReadFile(filepath.Join(bin, name+".log"))
		sessionOK(t, err)
		dir, rest, _ := strings.Cut(string(log), "\n")
		env, args, _ := strings.Cut(rest, "\n")
		want := "||tui.keymap.global.open_agents=[]"
		if _, err := os.Stat(filepath.Join(bin, "codex.refuses-keys")); err == nil {
			want = "||"
		}
		if name == "claude" {
			want = "1||"
		}
		if env != want {
			t.Fatalf("%s launched with %q, want %q", name, env, want)
		}
		return dir, args
	}
	// Harness configuration lives here for the overview and its harnesses;
	// nothing may write it.
	harnessConfig := filepath.Join(f.root, "harness-config")
	configEnv := []string{"SHIPIT_CLAUDE_CONFIG_DIR=" + filepath.Join(harnessConfig, "claude"), "SHIPIT_CODEX_HOME=" + filepath.Join(harnessConfig, "codex")}
	brief := "Shipit task " + string(task.ID) + " in project " + string(owner.ID) + " (backlog, revision 1): Broken login"
	token := regexp.MustCompile(`, session [0-9a-f-]{36}\):`)
	withoutToken := func(args string) string {
		t.Helper()
		if len(token.FindAllStringIndex(args, -1)) != 1 {
			t.Fatalf("expected one dispatch token: %q", args)
		}
		return token.ReplaceAllString(args, "):")
	}

	cmd := f.command(t)
	cmd.Dir = repo
	cmd.Env = append(append(cmd.Env, configEnv...), "PATH="+bin)
	expect, send, resize, wait := runOverviewTTY(t, cmd)
	// The saved investigate role makes Codex the Backlog default.
	expect(" in Codex")
	send("s")
	expect("Run shipit-investigate in Codex")
	expect("full access")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	send("done\r")
	expect("Codex session ended")
	if dir, args := launched("codex"); dir != root || withoutToken(args) != "2|--sandbox=danger-full-access $shipit-investigate "+brief {
		t.Fatalf("codex launched in %q with %q", dir, args)
	}
	// A custom prompt, switched to Claude in review, fails with status 3.
	expect("custom prompt")
	send("c")
	expect("Prompt for Codex")
	send("Why does it fail?\r")
	expect(" launch ")
	send("h")
	// The renderer redraws only the changed cells of "Codex" to "Claude".
	expect("laude in ")
	send("\r")
	expect("FIXTURE HARNESS claude on a terminal")
	send("fail\r")
	expect("Claude exited with status 3.")
	if dir, args := launched("claude"); dir != root || withoutToken(args) != "1|"+brief+"\n\nWhy does it fail?" {
		t.Fatalf("claude launched in %q with %q", dir, args)
	}
	// Ctrl-C reaches the harness, not the overview.
	expect("shipit-investigate")
	send("s")
	expect("Run shipit-investigate in Claude")
	send("\r")
	expect("FIXTURE HARNESS claude on a terminal")
	send("\x03")
	expect("Claude was stopped by a signal.")
	// Ctrl-Z stops the harness. Shipit is no job-control shell, so it
	// continues the harness instead of waiting on it forever.
	expect("Background sessions need tmux")
	send("s")
	expect("Run shipit-investigate in Claude")
	send("\r")
	expect("FIXTURE HARNESS claude on a terminal")
	send("\x1a")
	// Let the stop land before the harness has input to read.
	time.Sleep(300 * time.Millisecond)
	send("done\r")
	expect("Claude session ended")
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
	expect("none running")
	expect("Codex is not on PATH.")
	send("h")
	// The renderer redraws only the changed cells of the footer.
	expect("custom prompt")
	send("s")
	expect("Run shipit-investigate in Claude")
	send("\r")
	expect("Claude could not start.")
	send("q")
	wait(0)

	// A phase skill that is not installed for the harness is sent inline,
	// as its full bundled text.
	sessionOK(t, os.RemoveAll(filepath.Join(repo, ".agents", "skills", "shipit-investigate")))
	cmd = f.command(t)
	cmd.Dir = repo
	cmd.Env = append(append(cmd.Env, configEnv...), "PATH="+bin)
	expect, send, _, wait = runOverviewTTY(t, cmd)
	expect(" in Codex (inline)")
	send("s")
	expect("Run shipit-investigate in Codex (sent inline)")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	send("done\r")
	expect("Codex session ended")
	doc, err := (skills.Source{}).Skill("shipit-investigate", "shipit-investigate/SKILL.md")
	sessionOK(t, err)
	inline := "2|--sandbox=danger-full-access Shipit sent the shipit-investigate skill inline because it is not installed in Codex."
	if _, args := launched("codex"); !strings.HasPrefix(args, inline) || !strings.HasSuffix(withoutToken(args), doc.Text()+"\n</shipit-skill>\n\n"+brief) {
		t.Fatalf("inline codex prompt %q", args)
	}
	send("q")
	wait(0)

	// Started in a linked worktree of the project, it runs there.
	cmd = f.command(t)
	cmd.Dir = linked
	cmd.Env = append(append(cmd.Env, configEnv...), "PATH="+bin)
	expect, send, resize, wait = runOverviewTTY(t, cmd)
	expect("Broken login")
	send("\r")
	expect("none running")
	resize(30, 99)
	expect("In " + linkedRoot)
	send("s")
	expect("Opens Codex in ")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	send("done\r")
	expect("Codex session ended")
	if dir, _ := launched("codex"); dir != linkedRoot {
		t.Fatalf("codex launched in %q, want the linked worktree", dir)
	}
	send("q")
	wait(0)

	// Started anywhere else, it runs in the registered repository.
	cmd = f.command(t)
	cmd.Env = append(append(cmd.Env, configEnv...), "PATH="+bin)
	expect, send, resize, wait = runOverviewTTY(t, cmd)
	expect("Dispatch Fixture")
	send("\r")
	expect("Broken login")
	send("\r")
	expect("none running")
	resize(30, 99)
	expect("In " + root)
	send("s")
	expect("Opens Codex in ")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	send("done\r")
	expect("Codex session ended")
	if dir, _ := launched("codex"); dir != root {
		t.Fatalf("codex launched in %q, want the registered worktree", dir)
	}
	send("q")
	wait(0)

	// A Codex that refuses the keymap override starts without it, and the
	// review and the sidebar say so.
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex.refuses-keys"), nil, 0o600))
	cmd = f.command(t)
	cmd.Dir = repo
	cmd.Env = append(append(cmd.Env, configEnv...), "PATH="+bin)
	expect, send, _, wait = runOverviewTTY(t, cmd)
	expect(" in Codex (inline)")
	send("s")
	expect("Run shipit-investigate in Codex (sent inline)")
	expect("This Codex does not accept")
	send("\r")
	expect("FIXTURE HARNESS codex on a terminal")
	send("done\r")
	expect("Codex session ended")
	expect("This Codex does not accept")
	if _, args := launched("codex"); !strings.HasPrefix(args, inline) || !strings.HasSuffix(withoutToken(args), brief) {
		t.Fatalf("codex launched with %q", args)
	}
	send("q")
	wait(0)
	sessionOK(t, os.Remove(filepath.Join(bin, "codex.refuses-keys")))
	if _, err := os.Stat(harnessConfig); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dispatch wrote harness configuration: %v", err)
	}

	// A registered repository that is gone blocks dispatch with the reason.
	sessionOK(t, os.Rename(repo, repo+"-moved"))
	cmd = f.command(t)
	cmd.Env = append(append(cmd.Env, configEnv...), "PATH="+bin)
	expect, send, _, wait = runOverviewTTY(t, cmd)
	expect("Dispatch Fixture")
	send("\r")
	expect("✕ onboard-source's registered repository at " + root)
	send("s")
	expect("none running")
	expect("registered repository at")
	send("q")
	wait(0)
	sessionOK(t, os.Rename(repo+"-moved", repo))

	after := successJSON[tracking.Task](t, f, append([]string{"task", "get", "--task-id", string(task.ID)}, scope...)...)
	if !reflect.DeepEqual(task, after) {
		t.Fatalf("dispatch changed the task: before %+v after %+v", task, after)
	}
	status := successJSON[tracking.NativeStatus](t, f, "session", "status", "--project-id", string(owner.ID), string(task.ID))
	if status.Last != nil || len(status.Candidates) != 0 {
		t.Fatalf("dispatch recorded a native session: %+v", status)
	}
}

// A dispatch starts in the worktree of the task's project that shipit was
// started in, else in the repository registered for the project, wherever
// shipit was started.
func TestDispatchWorktreeFollowsTheRegisteredRepository(t *testing.T) {
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	root, err := filepath.EvalSymlinks(repo)
	sessionOK(t, err)
	linkedRoot, err := filepath.EvalSymlinks(linked)
	sessionOK(t, err)
	// Another project's bare repository has only a linked worktree, and a
	// third project was created without a repository.
	bare, tree, unboundRepo := filepath.Join(f.root, "other.git"), filepath.Join(f.root, "other-tree"), filepath.Join(f.root, "unbound")
	gitFixture(t, f.root, "clone", "-q", "--bare", repo, bare)
	gitFixture(t, bare, "worktree", "add", "--detach", "-q", tree)
	gitFixture(t, f.root, "init", "-q", unboundRepo)
	other, err := project.Discover(t.Context(), tree)
	sessionOK(t, err)
	treeRoot, err := filepath.EvalSymlinks(tree)
	sessionOK(t, err)
	unbound, err := project.Discover(t.Context(), unboundRepo)
	sessionOK(t, err)
	stop := f.startDaemon(t, "daemon")
	defer stop(syscall.SIGTERM)
	skillArgs := prepareOnboardingSkills(t, f)
	for _, dir := range []string{repo, tree} {
		cmd := f.command(t, append([]string{"init", "--no-service"}, skillArgs...)...)
		cmd.Dir = dir
		if got := runCommand(t, cmd); got.code != 0 {
			t.Fatalf("onboarding %s: %#v", dir, got)
		}
	}
	successJSON[tracking.Project](t, f, "project", "create", "--project-id", string(unbound.ID), "--name", "Unbound")
	client := daemon.Client{RuntimeDir: f.run}
	resolve := func(cwd string, id project.ID) (string, string) {
		t.Helper()
		t.Chdir(cwd)
		return dispatchWorktree(t.Context(), client, id)
	}
	for _, tc := range []struct {
		name, cwd    string
		owner        project.ID
		root, reason string
	}{
		{"main worktree", repo, owner.ID, root, ""},
		{"linked worktree", linked, owner.ID, linkedRoot, ""},
		{"unrelated directory", f.root, owner.ID, root, ""},
		{"another project's worktree", tree, owner.ID, root, ""},
		{"bare repository", f.root, other.ID, treeRoot, ""},
		{"no registered repository", repo, unbound.ID, "", "This project has no registered repository. Run shipit init in its Git worktree."},
	} {
		if dir, reason := resolve(tc.cwd, tc.owner); dir != tc.root || reason != tc.reason {
			t.Errorf("%s: %q %q, want %q %q", tc.name, dir, reason, tc.root, tc.reason)
		}
	}
	// A listed worktree that is gone is not used.
	sessionOK(t, os.RemoveAll(tree))
	common, err := filepath.EvalSymlinks(bare)
	sessionOK(t, err)
	want := "other.git's registered repository at " + homeDir(common) + " has no working tree that Git confirms. Restore one to dispatch."
	if dir, reason := resolve(f.root, other.ID); dir != "" || reason != want {
		t.Errorf("removed worktree: %q %q", dir, reason)
	}
	if _, reason := dispatchWorktree(t.Context(), daemon.Client{RuntimeDir: filepath.Join(f.root, "no-daemon")}, owner.ID); reason !=
		"Shipit could not read this project's registered repository. Check that the daemon is running." {
		t.Errorf("without a daemon: %q", reason)
	}

	// The panel's check names the directory and caches it until the next
	// dispatch; the launch always resolves again.
	t.Setenv("PATH", dispatchPath(t, f, "claude-bin", map[string]string{"claude": dispatchHarness}))
	session := overviewSession{client: client, targets: &dispatchTargets{}}
	if dir, reason := session.dispatchCheck(owner.ID, overview.Claude); dir != homeDir(root) || reason != "" {
		t.Fatalf("check: %q %q", dir, reason)
	}
	t.Setenv("PATH", dispatchPath(t, f, "git-only-bin", nil))
	if dir, reason := session.dispatchCheck(owner.ID, overview.Codex); dir != homeDir(root) ||
		reason != "Codex is not on PATH. Install it or add it to PATH, or press h to switch." {
		t.Fatalf("check without Codex: %q %q", dir, reason)
	}
	request := overview.Dispatch{ProjectID: owner.ID, TaskID: "task", Harness: overview.Claude, Prompt: "/shipit-investigate brief", Dir: homeDir(root)}
	var known problem
	foreground := sessionhost.NewForeground()
	if _, _, err := runDispatch(t.Context(), client, config.Config{}, foreground, &codexKeys{}, request, ""); !errors.As(err, &known) || known.Code != "dispatch_cli" {
		t.Fatalf("missing harness: %v", err)
	}
	request.Dir = homeDir(linkedRoot)
	if _, _, err := runDispatch(t.Context(), client, config.Config{}, foreground, &codexKeys{}, request, ""); !errors.As(err, &known) || known.Code != "dispatch_worktree" ||
		known.Message != "The project's directory changed since the review. Review the dispatch again." {
		t.Fatalf("changed directory: %v", err)
	}
	sessionOK(t, os.Rename(repo, repo+"-moved"))
	missing := "onboard-source's registered repository at " + homeDir(root) + " is missing. Restore it there to dispatch."
	if dir, reason := session.dispatchCheck(owner.ID, overview.Claude); dir != homeDir(root) || reason == missing {
		t.Fatalf("the panel check was not cached: %q %q", dir, reason)
	}
	request.Dir = homeDir(root)
	if _, _, err := runDispatch(t.Context(), client, config.Config{}, foreground, &codexKeys{}, request, ""); !errors.As(err, &known) || known.Code != "dispatch_worktree" || known.Message != missing {
		t.Fatalf("launch after the repository moved: %v", err)
	}
	session.targets.clear()
	if dir, reason := session.dispatchCheck(owner.ID, overview.Claude); dir != "" || reason != missing {
		t.Fatalf("check after the repository moved: %q %q", dir, reason)
	}
	sessionOK(t, os.Rename(repo+"-moved", repo))

	home, _ := os.UserHomeDir()
	if got := homeDir(home + "/dev/kurumin"); got != "~/dev/kurumin" {
		t.Errorf("home path shown as %q", got)
	}
	if got := homeDir(home + "-other/dev"); got != home+"-other/dev" {
		t.Errorf("sibling of home shown as %q", got)
	}

	// The project's launch settings reach the harness options of every
	// launch kind, for the request's phase, and a missing extra directory
	// refuses the launch.
	bin := dispatchPath(t, f, "launch-bin", map[string]string{"claude": dispatchHarness, "codex": dispatchHarness})
	t.Setenv("PATH", bin)
	extra := filepath.Join(f.root, "extra")
	sessionOK(t, os.Mkdir(extra, 0700))
	settingsPath := filepath.Join(f.root, "launch-config.json")
	sessionOK(t, os.WriteFile(settingsPath, []byte(`{"version":1,"roles":{"investigate":{"harness":"codex","model":"role-model"}},
		"projects":{"`+string(owner.ID)+`":{"roles":{},"launch":{
		"claude-code":{"default":{"model":"opus","effort":"high","permission":"plan","add_dirs":["`+extra+`"]},
			"phases":{"build":{"permission":"acceptEdits"},"qa":{"add_dirs":["`+extra+`/gone"]}}},
		"codex":{"phases":{"qa":{"model":"gpt-x","effort":"low","sandbox":"danger-full-access","approval":"on-request","add_dirs":["`+extra+`"]}}}}}}}`), 0600))
	settings, err := config.Load(settingsPath)
	sessionOK(t, err)
	host := &recordingHost{}
	keys := &codexKeys{checked: true, off: true}
	request = overview.Dispatch{ProjectID: owner.ID, TaskID: "task", Harness: overview.Claude, Prompt: "brief", Dir: homeDir(root), Phase: tracking.PhaseBuild}
	if _, _, err := runDispatch(t.Context(), client, settings, host, keys, request, ""); err != nil {
		t.Fatal(err)
	}
	host.launched(t, root, filepath.Join(bin, "claude"), "--add-dir="+extra, "--model", "opus", "--effort", "high", "--permission-mode", "acceptEdits", "brief")
	// Without launch settings the phase role's model applies to its harness.
	request.Harness, request.Phase = overview.Codex, tracking.PhaseBacklog
	if _, _, err := runDispatch(t.Context(), client, settings, host, keys, request, ""); err != nil {
		t.Fatal(err)
	}
	host.launched(t, root, filepath.Join(bin, "codex"), "-c", "tui.keymap.global.open_agents=[]", "-m", "role-model", "brief")
	request.Phase = tracking.PhaseQA
	if _, _, err := runDispatch(t.Context(), client, settings, host, keys, request, ""); err != nil {
		t.Fatal(err)
	}
	host.launched(t, root, filepath.Join(bin, "codex"), "-c", "tui.keymap.global.open_agents=[]", "-m", "gpt-x",
		"-c", `model_reasoning_effort="low"`, "--sandbox=danger-full-access", "-a", "on-request", "--add-dir", extra, "brief")
	resumable, err := client.CreateTask(t.Context(), owner.ID, tracking.NewTask{Title: "Resume launch settings", Phase: tracking.PhaseQA})
	sessionOK(t, err)
	reopen := overview.Reopen{ProjectID: owner.ID, TaskID: resumable.ID, Phase: tracking.PhaseQA,
		Conversation: conversations.Conversation{Harness: "codex", ID: "22222222-2222-4222-8222-222222222222", Dir: root}}
	if _, _, err := runReopen(t.Context(), client, settings, host, keys, reopen); err != nil {
		t.Fatal(err)
	}
	host.launched(t, root, filepath.Join(bin, "codex"), "resume", "-c", "tui.keymap.global.open_agents=[]", "-m", "gpt-x",
		"-c", `model_reasoning_effort="low"`, "--sandbox=danger-full-access", "-a", "on-request", "--add-dir", extra, reopen.Conversation.ID)
	session = overviewSession{settings: settings}
	if got := session.launchProfile(owner.ID, overview.Codex, tracking.PhaseQA); got != "gpt-x · effort low · full access · approval on-request · +1 dir" {
		t.Fatalf("codex profile %q", got)
	}
	if got := session.launchProfile(owner.ID, overview.Claude, tracking.PhaseShip); got != "opus · effort high · plan mode · +1 dir" {
		t.Fatalf("claude profile %q", got)
	}
	missingDir := "The extra directory " + extra + "/gone configured for Claude is missing or not a directory. " +
		"Restore it, or change it with shipit project launch set or unset."
	request.Harness, request.Phase = overview.Claude, tracking.PhaseQA
	if _, _, err := runDispatch(t.Context(), client, settings, host, keys, request, ""); !errors.As(err, &known) ||
		known.Code != "launch_directory" || known.Message != missingDir {
		t.Fatalf("missing extra directory: %v", err)
	}
	reopen.Conversation.Harness = "claude"
	if _, _, err := runReopen(t.Context(), client, settings, host, keys, reopen); !errors.As(err, &known) || known.Code != "launch_directory" {
		t.Fatalf("missing extra directory on resume: %v", err)
	}
	reopen.Conversation.Harness, reopen.Phase = "codex", tracking.PhaseBacklog
	if _, _, err := runReopen(t.Context(), client, settings, host, keys, reopen); !errors.As(err, &known) || known.Code != "reopen_phase" {
		t.Fatalf("resuming a card after its reviewed phase changed: %v", err)
	}
	if len(host.specs) != 4 {
		t.Fatalf("refused launches started sessions: %d", len(host.specs))
	}
}

func TestCardDispatchVerifiesTheDiscoveredWorktreeRoot(t *testing.T) {
	f := cliFixture{root: shortTempDir(t)}
	repo, _ := prepareOnboardingRepo(t, f)
	owner, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	bin := dispatchPath(t, f, "unusable-worktree", nil)
	git := filepath.Join(bin, "git")
	sessionOK(t, os.Remove(git))
	script := "#!/bin/sh\n" +
		"case \"$2\" in\n" +
		"  --is-inside-work-tree) printf 'true\\n%s\\n' \"$SHIPIT_FIXTURE_COMMON_DIR\" ;;\n" +
		"  --show-toplevel) printf '%s\\n' \"$SHIPIT_FIXTURE_MISSING_ROOT\" ;;\n" +
		"  *) exit 1 ;;\nesac\n"
	sessionOK(t, os.WriteFile(git, []byte(script), 0o700))
	t.Setenv("PATH", bin)
	t.Setenv("SHIPIT_FIXTURE_COMMON_DIR", owner.CommonDir)
	t.Setenv("SHIPIT_FIXTURE_MISSING_ROOT", filepath.Join(f.root, "missing"))
	root, reason := dispatchWorktree(t.Context(), daemon.Client{RuntimeDir: filepath.Join(f.root, "no-daemon")}, owner.ID)
	if root != "" || !strings.Contains(reason, "registered repository") {
		t.Fatalf("card dispatch accepted an unresolved Git worktree: root %q, reason %q", root, reason)
	}
}

// recordingHost records the sessions it is asked to start and ends each at once.
type recordingHost struct{ specs []sessionhost.Spec }

func (h *recordingHost) Available() error { return nil }
func (h *recordingHost) Start(_ context.Context, spec sessionhost.Spec) (sessionhost.Session, error) {
	h.specs = append(h.specs, spec)
	return sessionhost.Session{ID: "recorded", Labels: spec.Labels, Dir: spec.Dir}, nil
}
func (h *recordingHost) List(context.Context) ([]sessionhost.Session, error) { return nil, nil }
func (h *recordingHost) Attach(context.Context, string, sessionhost.Terminal) (sessionhost.Ending, error) {
	return sessionhost.Exited, nil
}
func (h *recordingHost) Kill(context.Context, string) error { return nil }

func (h *recordingHost) launched(t *testing.T, dir string, argv ...string) {
	t.Helper()
	last := h.specs[len(h.specs)-1]
	if last.Dir != dir || !reflect.DeepEqual(last.Argv, argv) {
		t.Fatalf("launched %q in %q, want %q in %q", last.Argv, last.Dir, argv, dir)
	}
}
