package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestAutopilotFiveInteractiveSlotsCLI(t *testing.T) {
	f := newCLIFixture(t)
	_, repo := prepareOnboardingRepo(t, f)
	identity, err := project.Discover(t.Context(), repo)
	sessionOK(t, err)
	for _, dir := range []string{f.config, f.data} {
		sessionOK(t, os.Mkdir(dir, 0700))
	}
	db, err := store.Open(filepath.Join(f.data, "shipit.db"))
	sessionOK(t, err)
	local := tracking.NewLocal(db, nil)
	_, err = local.CreateProject(identity.ID, tracking.ProjectDraft{Name: "Five slots"})
	sessionOK(t, err)
	_, err = local.EnsureProjectRepository(identity)
	sessionOK(t, err)
	sessionOK(t, db.Close())
	writeOnboardingFile(t, filepath.Join(f.config, "SKILL.md"), "---\nname: inspect\ndescription: Synthetic skill\n---\nReport the outcome.\n")
	writeOnboardingFile(t, filepath.Join(f.config, "config.json"), fmt.Sprintf(`{"version":1,"flows":{"five":{"phases":[{"name":"build","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"on","concurrency":5}},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"five"}}}`, identity.ID))
	bin := filepath.Join(f.root, "providers")
	sessionOK(t, os.Mkdir(bin, 0700))
	script := `#!/bin/sh
set -eu
test -t 0 && test -n "$TMUX_PANE"
for prompt do :; done
read -r task project revision run <<DATA
$(printf '%s\n' "$prompt" | awk '/^\$inspect Shipit task/ {gsub(/[,).]/,""); print $4, $7, $11, $13}')
DATA
test -n "$run"
while [ ! -e ` + quoteBuildFixtureArg(filepath.Join(f.root, "finish-")) + `"$task" ]; do sleep 0.1; done
exec "$SHIPIT_BIN" task report --project-id "$project" --task-id "$task" --revision "$revision" --run-id "$run" --actor fixture --status complete --to-phase done --summary Finished
`
	sessionOK(t, os.WriteFile(filepath.Join(bin, "codex"), []byte(script), 0700))
	cmd := f.command(t, "daemon")
	cmd.Env = append(cmd.Env, "PATH="+bin+":"+os.Getenv("PATH"))
	stop := startCLIDaemon(t, cmd, f.run)
	defer stop(syscall.SIGTERM)
	scope := string(identity.ID)
	var cards []tracking.Task
	for i := range 6 {
		cards = append(cards, successJSON[tracking.Task](t, f, "task", "create", "--project-id", scope, "--title", fmt.Sprintf("Card %d", i)))
	}
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", scope, "--revision", "0", "--actor", "fixture")
	for _, card := range cards[:5] {
		waitCLITask(t, f, identity.ID, card.ID, tracking.StatusRunning, 15*time.Second)
	}
	waitCLITask(t, f, identity.ID, cards[5].ID, tracking.StatusQueued, time.Second)
	host := sessionhost.NewTmux(f.run, []string{f.binary, "session-exec"})
	panes, err := host.List(t.Context())
	sessionOK(t, err)
	if len(panes) != 5 {
		t.Fatalf("got %d sessions for five occupied slots", len(panes))
	}
	byTask := map[string]bool{}
	byRun := map[string]bool{}
	for _, pane := range panes {
		if pane.Labels.Project != scope || !tracking.RunID(pane.Labels.Run).Valid() || byRun[pane.Labels.Run] {
			t.Fatalf("unexpected session identity: %+v", pane.Labels)
		}
		byTask[pane.Labels.Task], byRun[pane.Labels.Run] = true, true
	}
	for _, card := range cards[:5] {
		if !byTask[string(card.ID)] {
			t.Fatalf("missing session for %s", card.ID)
		}
	}
	finish := func(card tracking.Task) {
		writeOnboardingFile(t, filepath.Join(f.root, "finish-"+string(card.ID)), "")
	}
	finish(cards[0])
	waitCLITask(t, f, identity.ID, cards[5].ID, tracking.StatusRunning, 15*time.Second)
	for _, card := range cards[1:] {
		finish(card)
	}
	for _, card := range cards {
		waitCLITask(t, f, identity.ID, card.ID, tracking.StatusComplete, 8*time.Second)
	}
}
