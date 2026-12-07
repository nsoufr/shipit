package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestInvestigationCLIUsesOwnedContinuation(t *testing.T) {
	f, task, linked, _, marker, stop := investigationCLIFixture(t)
	defer stop(syscall.SIGTERM)
	inbox := successJSON[tracking.Page[tracking.InboxEntry]](t, f, "inbox", "list", "--repo", linked)
	native := successJSON[tracking.NativeStatus](t, f, "session", "status", "--repo", linked, string(task.ID))
	launches, err := os.ReadFile(marker)
	sessionOK(t, err)
	if len(inbox.Items) != 1 || inbox.Items[0].Kind != tracking.InboxShapingHandoff || len(native.Candidates) != 1 ||
		!strings.Contains(inbox.Items[0].ActionHint, string(native.Candidates[0])) || string(launches) != "batch\n" ||
		task.DecisionVersion != 0 || task.OriginalReport != "Original from the CLI fixture" {
		t.Fatalf("unexpected persisted handoff: task=%+v inbox=%+v native=%+v launches=%q", task, inbox, native, launches)
	}
}

func investigationCLIFixture(t *testing.T) (cliFixture, tracking.Task, string, string, string, func(os.Signal) cliResult) {
	t.Helper()
	f := newCLIFixture(t)
	repo, linked := prepareOnboardingRepo(t, f)
	revision := exec.CommandContext(t.Context(), "git", "-C", repo, "rev-parse", "HEAD")
	output, err := revision.Output()
	sessionOK(t, err)
	commit := strings.TrimSpace(string(output))
	identity, err := project.Discover(t.Context(), linked)
	sessionOK(t, err)
	sessionOK(t, os.Mkdir(f.data, 0700))
	sessionOK(t, os.Mkdir(f.config, 0700))
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "config.json"), []byte(`{"version":1,"global_concurrency":1,"roles":{"investigate":{"harness":"codex","model":"cli-fixture"}}}`), 0600))
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "CLI investigation fixture"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	task, err := local.CreateTask(identity.ID, tracking.NewTask{Title: "CLI investigation fixture", OriginalReport: "Original from the CLI fixture"})
	sessionOK(t, err)
	sessionOK(t, db.Close())
	bin := filepath.Join(f.root, "synthetic-providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	marker := filepath.Join(f.root, "batch-count")
	report := fmt.Sprintf(`{"revision":%q,"observations":["Linked worktrees share this Git source"],"commands":["git rev-parse HEAD"],"hypotheses":[],"gaps":[],"questions":["Which files matter?"]}`, commit)
	text, err := json.Marshal(report)
	sessionOK(t, err)
	script := `#!/bin/sh
set -eu
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
"resume --help")
    printf '%s\n' 'Usage: codex resume [OPTIONS] [SESSION_ID]' '  --cd <DIR> Working root' '  --no-daemon Embedded'
    exit ;;
esac
if [ "$1" = resume ]; then
    test "$2" = --no-daemon
    test "$3" = --cd
    test "$4" = "$(pwd -P)"
    test "$5" = '` + cliNativeUUID + `'
    test "$(git rev-parse HEAD)" = ` + commit + `
    printf 'Same investigation conversation\n'
    IFS= read -r line
    test "$line" = 'Human reviewed the plan'
    exit
fi
test "$1" = exec
test "$4" = --sandbox=read-only
test "$5" = --model=cli-fixture
test "$(git rev-parse HEAD)" = ` + commit + `
/bin/cat >/dev/null
printf 'batch\n' >> '` + marker + `'
/bin/cat <<'JSONL'
{"type":"thread.started","thread_id":"` + cliNativeUUID + `"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"answer","type":"agent_message","text":` + string(text) + `}}
{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}
JSONL
`
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700))
	sessionOK(t, os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 99\n"), 0700))
	start := func() func(os.Signal) cliResult {
		cmd := f.command(t, "daemon")
		cmd.Env = append(cmd.Env, "PATH="+bin+":"+os.Getenv("PATH"))
		return startCLIDaemon(t, cmd, f.run)
	}
	stop := start()
	taskScope := []string{"--repo", linked, "--task-id", string(task.ID)}
	get := append([]string{"task", "get"}, taskScope...)
	if before := successJSON[tracking.Task](t, f, get...); before.Status != tracking.StatusQueued {
		t.Fatalf("disabled project changed task: %+v", before)
	}
	_ = successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable",
		"--repo", linked, "--revision", "0", "--actor", "fixture operator")
	client := daemon.Client{RuntimeDir: f.run}
	deadline := time.Now().Add(5 * time.Second)
	for {
		task, err = client.GetTask(t.Context(), identity.ID, task.ID)
		sessionOK(t, err)
		if task.Status == tracking.StatusWaitingForUser {
			break
		}
		if !time.Now().Before(deadline) || task.Status == tracking.StatusFailed {
			t.Fatalf("task did not reach a handoff: %+v", task)
		}
		time.Sleep(10 * time.Millisecond)
	}
	task = successJSON[tracking.Task](t, f, get...)
	stop(syscall.SIGTERM)
	stop = start()
	return f, task, linked, commit, marker, stop
}
