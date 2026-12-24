package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func nativeFlowCLIFixture(t *testing.T) (cliFixture, tracking.Task, string, string, func(os.Signal) cliResult) {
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

	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "CLI native flow fixture"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	task, err := local.CreateTask(identity.ID, tracking.NewTask{Title: "CLI native flow fixture", OriginalReport: "Original from the CLI fixture", Phase: tracking.PhaseBacklog})
	sessionOK(t, err)
	_, err = local.EnableProjectExecution(identity.ID, 0, "fixture operator")
	sessionOK(t, err)
	settings, err := config.Load(filepath.Join(f.config, "config.json"))
	sessionOK(t, err)
	claim, err := local.Reservations(settings).Reserve(identity.ID, task.ID, task.Revision)
	sessionOK(t, err)
	prior, err := local.BindRun(identity.ID, claim.ID, claim.Revision)
	sessionOK(t, err)
	resources, err := daemon.NewResources(local, f.data)
	sessionOK(t, err)
	_, err = resources.Acquire(t.Context(), identity.ID, prior.ID, repo, commit, nil)
	sessionOK(t, err)
	bin := filepath.Join(f.root, "synthetic-providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	marker := filepath.Join(f.root, "batch-count")
	// A test can install another Codex with a file beside the executable:
	// codex.version is its banner, and codex.keys makes the resumed session
	// answer each line it reads until it is told to end.
	script := `#!/bin/sh
set -eu
case "$*" in
--version)
    if [ -f "$0.version" ]; then /bin/cat "$0.version"; else printf 'codex-cli 0.174.0\n'; fi
    exit ;;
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
    if [ -f "$0.keys" ]; then
        printf 'Waiting for keys in %s\n' "$(stty size)"
        while IFS= read -r line; do
            case "$line" in
            size) printf 'size is %s\n' "$(stty size)" ;;
            end)
                i=0
                while [ "$i" -lt 400 ]; do printf 'closing line %s\n' "$i"; i=$((i + 1)); done
                exit ;;
            *) printf 'read <%s>\n' "$line" ;;
            esac
        done
        exit 9
    fi
    printf 'Same phase skill conversation\n'
    IFS= read -r line
    test "$line" = 'Operator resumed the skill'
    exit
fi
test "$1" = exec
/bin/cat >/dev/null
printf 'batch\n' >> '` + marker + `'
/bin/cat <<'JSONL'
{"type":"thread.started","thread_id":"` + cliNativeUUID + `"}
{"type":"turn.started"}
{"type":"turn.completed","usage":{"input_tokens":1,"cached_input_tokens":0,"output_tokens":1,"reasoning_output_tokens":0}}
JSONL
`
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700))
	sessionOK(t, os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 99\n"), 0700))
	batch, err := harness.DiscoverCodex(t.Context(), filepath.Join(bin, "codex"))
	sessionOK(t, err)
	invocation, err := batch.Invocation(harness.CodexRequest{Prompt: "Archived batch fixture", Timeout: 3 * time.Second})
	sessionOK(t, err)
	runner, err := daemon.NewRunner(resources)
	sessionOK(t, err)
	previous, err := runner.Execute(t.Context(), identity.ID, prior.ID, prior.Revision, invocation, nil)
	sessionOK(t, err)
	if previous.Completion == nil || previous.Completion.Result == nil || previous.Completion.Result.Continuation.SessionID != cliNativeUUID {
		t.Fatalf("archived batch did not preserve native identity: %+v", previous)
	}
	sessionOK(t, db.Close())
	cmd := f.command(t, "daemon")
	cmd.Env = append(cmd.Env, "PATH="+bin+":"+os.Getenv("PATH"))
	stop := startCLIDaemon(t, cmd, f.run)
	return f, task, linked, marker, stop
}
