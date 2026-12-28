package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

func timeoutFlowConfig(owner project.ID, autopilot string) []byte {
	return []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","retries":1,%s}}],"done":"intake"}},"projects":{%q:{"flow":"fixture"}}}`, autopilot, owner))
}

func TestTask77HeadlessRunsUseTheirPhaseTimeout(t *testing.T) {
	claude := harnessFixture(t, `#!/bin/sh
case "$1" in
--version) printf '2.1.337 (Claude Code)\n'; exit ;;
--help)
    cat <<'HELP'
Usage: claude [options] [command] [prompt]
  --input-format <format>        Input (choices: "text", "stream-json")
  --output-format <format>       Output (choices: "text", "json", "stream-json")
  --permission-mode <mode>        Permission mode (choices: "acceptEdits", "dontAsk", "plan")
  --permission-prompts <target>   Who answers prompts (choices: "host", "none", default: "host")
  --model <model>                Model for this session
  --settings <file-or-json>      Additional settings
  -p, --print                    Print and exit
  --verbose                      Verbose output
HELP
    exit ;;
esac
exit 9
`)
	w := autopilotWorker{cfg: Config{nativeCodexPath: harnessFixture(t, autopilotCodexProbe), nativeClaudePath: claude}}
	owner := project.ID(strings.Repeat("a", 64))
	for _, name := range []string{"codex", "claude-code"} {
		for field, want := range map[string]time.Duration{"": 30 * time.Minute, `,"timeout":"90m"`: 90 * time.Minute} {
			t.Run(name+field, func(t *testing.T) {
				file := filepath.Join(t.TempDir(), "config.json")
				resourceOK(t, os.WriteFile(file, timeoutFlowConfig(owner, fmt.Sprintf(`"harness":%q%s`, name, field)), 0600))
				settings, err := config.Load(file)
				resourceOK(t, err)
				_, definition := settings.Flow(owner)
				profile := config.LaunchProfile{Model: claudeFixtureModel, Permission: "dontAsk", AllowShipitCLI: true}
				if name == "codex" {
					profile = config.LaunchProfile{}
				}
				invocation, err := w.invocation(t.Context(), definition.Phases[0].Autopilot, profile, "fixture", "/fixture/shipit", harness.CardServer{})
				resourceOK(t, err)
				if invocation.Timeout != want {
					t.Fatalf("limit = %s, want %s", invocation.Timeout, want)
				}
			})
		}
	}
}

// A managed session launched with a one-minute limit stops there, on a fake
// clock, though the configuration was edited after it started.
func TestTask77ManagedSessionStopsAtItsPhaseTimeout(t *testing.T) {
	f, w, _, _ := autopilotRetentionFixture(t, time.Second)
	runtime := layout(t).RuntimeDir
	resourceOK(t, os.Mkdir(runtime, 0700))
	configFile := f.resources.configFile
	resourceOK(t, os.WriteFile(configFile, timeoutFlowConfig(f.owner, `"harness":"codex","timeout":"1m"`), 0600))
	bin := t.TempDir()
	edited := filepath.Join(bin, "edited.json")
	resourceOK(t, os.WriteFile(edited, timeoutFlowConfig(f.owner, `"harness":"codex","timeout":"24h"`), 0600))
	q := codexShellLiteral
	sessions, status := filepath.Join(bin, "sessions"), filepath.Join(bin, "status-dir")
	// Stands for Shipit's tmux server: its session starts at once.
	resourceOK(t, os.WriteFile(filepath.Join(bin, "tmux"), []byte(`#!/bin/sh
set -eu
socket=$3
shift 5
case "$1" in
-V) echo 'tmux 3.4' ;;
list-sessions) cat `+q(sessions)+` ;;
new-session)
    label() { printf '%s\n' "$args" | sed -n "/^$1\$/{n;p;q;}"; }
    args=$(printf '%s\n' "$@")
    launch=$(label session-exec)
    dir=$(sed 's/.*"status_dir":"\([^"]*\)".*/\1/' "$launch")
    printf '%s|1|1|%s|%s|codex|%s|%s|||%s|/\n' "$(label -s)" "$(label @shipit-project)" "$(label @shipit-task)" \
        "$(label @shipit-kind)" "$(label @shipit-phase)" "$(label @shipit-run)" >`+q(sessions)+`
    cp `+q(edited)+` `+q(configFile)+`
    printf '%s' "$dir" >`+q(status)+`
    : >"$dir/`+sessionhost.ManagedStarted+`"
    : >"$socket"
    echo 1 ;;
esac
`), 0700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	t.Setenv("SHIPIT_CODEX_HOME", t.TempDir())
	w.cfg = Config{RuntimeDir: runtime, ConfigFile: configFile, nativeCodexPath: "/bin/true"}
	settings, err := config.Load(configFile)
	resourceOK(t, err)
	view, err := resolveFlow(t.Context(), f.local, configFile, f.owner, "")
	resourceOK(t, err)
	task, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Slow build"})
	resourceOK(t, err)
	claim, _, err := f.local.TriggerAutopilot(view, "intake", task.ID, task.Revision, "fixture")
	resourceOK(t, err)
	run, err := f.local.BindRun(f.owner, claim.ID, claim.Revision)
	resourceOK(t, err)
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		done := make(chan struct{})
		var stopped time.Duration
		// Stands for the launcher, which ends the harness when asked.
		go func() {
			for {
				select {
				case <-done:
					return
				case <-time.After(50 * time.Millisecond):
				}
				dir, _ := os.ReadFile(status)
				if _, err := os.Stat(filepath.Join(string(dir), sessionhost.ManagedStop)); len(dir) != 0 && err == nil && stopped == 0 {
					stopped = time.Since(start)
					resourceOK(t, os.WriteFile(filepath.Join(string(dir), sessionhost.ManagedExit), []byte("-1"), 0600))
				}
			}
		}()
		resourceOK(t, w.executeRun(t.Context(), settings, view, view.Definition.Phases[0], run, task, "", true))
		close(done)
		synctest.Wait()
		if stopped < time.Minute || stopped > time.Minute+time.Second {
			t.Errorf("the session was stopped after %s, want 1m", stopped)
		}
	})
	execution, err := f.local.GetHarnessExecution(f.owner, run.ID)
	resourceOK(t, err)
	if !execution.InteractiveStarted || execution.Completion.Outcome != tracking.HarnessTimedOut {
		t.Fatalf("completion at the limit: %+v", execution.Completion)
	}
	card, err := f.local.GetTask(f.owner, task.ID)
	resourceOK(t, err)
	if card.Status != tracking.StatusQueued || card.Retry.Attempt != 1 {
		t.Fatalf("the timed out run did not schedule its retry: %+v", card)
	}
}
