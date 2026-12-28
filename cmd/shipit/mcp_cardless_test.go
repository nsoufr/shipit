package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/tracking"
)

// A run without a card gets no card server although its launch profile
// sets shipit_mcp: its harness starts, with no registration among its
// arguments and no credential variable named for a server.
func TestMCPRunWithoutACardGetsNoServerCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	bin := filepath.Join(f.root, "providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	prompt, arguments := filepath.Join(f.root, "harness prompt"), filepath.Join(f.root, "harness arguments")
	harness := fmt.Sprintf(`#!/bin/sh
case "$*" in
--version) printf 'codex-cli 0.174.0\n'; exit ;;
"exec --help")
    printf '%%s\n' 'Usage: codex exec [OPTIONS] [PROMPT]' '  [PROMPT] read from stdin' '  --json JSON output' '  --model <MODEL> Model' '  --sandbox <MODE>' '          [possible values: read-only, workspace-write]' '  --color <COLOR>' '          [possible values: never]'
    exit ;;
esac
set -eu
test -n "$SHIPIT_FLOW_CREDENTIAL"
cat >%[1]s
printf '%%s\n' "$@" >%[2]s.tmp
mv %[2]s.tmp %[2]s
printf '%%s\n' '{"type":"thread.started","thread_id":"00000000-0000-0000-0000-000000000082"}' '{"type":"turn.started"}' '{"type":"turn.completed","usage":{"input_tokens":1,"output_tokens":1}}'
`, quoteBuildFixtureArg(prompt), quoteBuildFixtureArg(arguments))
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(harness), 0700))
	server := f.command(t, "daemon")
	server.Env = append(server.Env, "PATH="+bin+":"+os.Getenv("PATH"))
	stop := startCLIDaemon(t, server, f.run)
	defer stop(syscall.SIGTERM)
	cmd := f.command(t, append([]string{"--json", "init"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	owner := string(registered.Owner)
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "---\nname: inspect\ndescription: Synthetic fixture\n---\nInspect input.\n")
	// Only a phase with a script takes a run without a card.
	sessionOK(t, os.WriteFile(filepath.Join(f.config, "discover"), []byte("#!/bin/sh\nexec sleep 120\n"), 0700))
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), `{"version":1,"flows":{"test":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","script":"./discover","default":"on"}},{"name":"done"}],"done":"done"}},"projects":{"`+owner+`":{"flow":"test","launch":{"codex":{"default":{"shipit_mcp":true}}}}}}`)
	successJSON[tracking.AutopilotState](t, f, "flow", "autopilot", "on", "--phase", "intake", "--project-id", owner)
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", owner, "--revision", "0", "--actor", "fixture")

	receipt := successJSON[daemon.PhaseRunReceipt](t, f, "flow", "run", "--project-id", owner, "--phase", "intake", "--input", `{"ticket":"cardless-82"}`)
	var seen []byte
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		var err error
		if seen, err = os.ReadFile(arguments); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the harness of the run without a card never started: %v", err)
		}
	}
	brief, err := os.ReadFile(prompt)
	sessionOK(t, err)
	if !receipt.RunID.Valid() || !strings.Contains(string(brief), "This run has no card") || !strings.Contains(string(brief), string(receipt.RunID)) ||
		!strings.Contains(string(brief), `{"ticket":"cardless-82"}`) {
		t.Fatalf("not the run without a card: receipt %+v, prompt %s", receipt, brief)
	}
	if !strings.HasPrefix(string(seen), "exec\n") || strings.Contains(string(seen), "mcp") || strings.Contains(string(seen), "SHIPIT_FLOW_CREDENTIAL") {
		t.Fatalf("a run without a card was given a server: %q", seen)
	}
	if page := successJSON[tracking.Page[tracking.Task]](t, f, "task", "list", "--project-id", owner); len(page.Items) != 0 {
		t.Fatalf("the run without a card has a card: %+v", page.Items)
	}
}
