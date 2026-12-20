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

	"github.com/contribyard/shipit/internal/tracking"
)

func TestPhaseWatcherCLI(t *testing.T) {
	f := newCLIFixture(t)
	repo, _ := prepareOnboardingRepo(t, f)
	proc := f.command(t, "daemon")
	proc.Env = append(proc.Env, "WATCHER_FIXTURE_ENV=present", "SHIPIT_BUILD_TOKEN_FIXTURE=private")
	stop := startCLIDaemon(t, proc, f.run)
	cmd := f.command(t, append([]string{"--json", "init", "--no-service"}, prepareOnboardingSkills(t, f)...)...)
	cmd.Dir = repo
	var registered observedOnboarding
	if got := runCommand(t, cmd); got.code != 0 || json.Unmarshal([]byte(got.out), &registered) != nil {
		t.Fatalf("register: %+v", got)
	}
	owner := string(registered.Owner)
	scope := []string{"--project-id", owner}
	writeOnboardingFile(t, filepath.Join(repo, "shipit.flow.json"), `{"phases":[{"name":"intake","statuses":["queued","em_revisao"],"watchers":[{"script":"./watch","args":["$task_id","prefix=$phase","$project_id","literal; exit 99"],"interval":"10s","timeout":"3s","statuses":["em_revisao"]}]},{"name":"done"}],"done":"done"}`)
	script := filepath.Join(repo, "watch")
	content := fmt.Sprintf(`#!/bin/sh
set -eu
test "$WATCHER_FIXTURE_ENV" = present
test -z "${SHIPIT_BUILD_TOKEN_FIXTURE+x}"
test "$PWD" = %s
test "$1" = "$SHIPIT_TASK_ID"
test "$2" = "prefix=$SHIPIT_PHASE"
test "$3" = "$SHIPIT_PROJECT_ID"
test "$4" = "literal; exit 99"
printf '%%s\n' '{"phase":"done","status":"complete"}'
printf '%%s\n' 'synthetic stderr' >&2
case "$(cat %s)" in
move)
    card=$("$SHIPIT_BIN" --json task get --project-id "$3" --task-id "$1")
    revision=$(printf '%%s' "$card" | sed -n 's/.*"revision":\([0-9][0-9]*\).*/\1/p')
    "$SHIPIT_BIN" --json task move --project-id "$3" --task-id "$1" --revision "$revision" --actor watcher-fixture --phase done --status queued
    ;;
hang) exec sleep 120 ;;
esac
`, quoteBuildFixtureArg(repo), quoteBuildFixtureArg(filepath.Join(f.root, "action")))
	writeOnboardingFile(t, script, content)
	action := filepath.Join(f.root, "action")
	writeOnboardingFile(t, action, "observe")
	validate := func() tracking.FlowView {
		t.Helper()
		view := successJSON[tracking.FlowView](t, f, "flow", "validate", "--project-id", owner)
		if view.Repository == nil {
			t.Fatal("repository candidate missing")
		}
		return view
	}
	accept := func() {
		t.Helper()
		view := validate()
		successJSON[tracking.FlowView](t, f, "flow", "accept", "--project-id", owner, "--digest", view.Repository.Digest)
	}
	accept()
	create := func(title string) tracking.Task {
		t.Helper()
		return successJSON[tracking.Task](t, f, "task", "create", "--project-id", owner, "--title", title)
	}
	move := func(task tracking.Task, status string) {
		t.Helper()
		successJSON[tracking.CardReceipt](t, f, "task", "move", "--project-id", owner, "--task-id", string(task.ID),
			"--revision", fmt.Sprint(task.Revision), "--actor", "fixture", "--phase", "intake", "--status", status)
	}
	selected, filtered := create("Watch this card"), create("Filter this card")
	move(selected, "em_revisao")
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", owner, "--revision", "0", "--actor", "fixture")
	log := func(task tracking.Task) string {
		return filepath.Join(f.data, "phase-watchers", owner, "intake", "1", string(task.ID), "latest.log")
	}
	until := func(label string, check func() bool) {
		t.Helper()
		const limit = 12 * time.Second
		deadline := time.Now().Add(limit)
		for !check() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", label)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	until("watcher stdout and stderr", func() bool {
		got, _ := os.ReadFile(log(selected))
		return strings.Contains(string(got), `{"phase":"done","status":"complete"}`) && strings.Contains(string(got), "synthetic stderr")
	})
	current := func() tracking.Task {
		t.Helper()
		return successJSON[tracking.Task](t, f, "task", "get", "--project-id", owner, "--task-id", string(selected.ID))
	}
	if got := current(); got.Phase != "intake" || got.Status != "em_revisao" {
		t.Fatalf("watcher output changed the card: %+v", got)
	}
	if _, err := os.Stat(log(filtered)); !os.IsNotExist(err) {
		t.Fatalf("queued card received filtered watcher: %v", err)
	}
	writeOnboardingFile(t, action, "hang")
	// A new execution generation starts a new attempt immediately. Exercise
	// timeout without extending this fixture's original observation deadline.
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "pause", "--project-id", owner, "--revision", "1", "--actor", "fixture")
	successJSON[tracking.ExecutionControl](t, f, "project", "execution", "enable", "--project-id", owner, "--revision", "2", "--actor", "fixture")
	inbox := func() []tracking.InboxEntry {
		t.Helper()
		page := successJSON[tracking.Page[tracking.InboxEntry]](t, f, append([]string{"inbox", "list"}, scope...)...)
		var notices []tracking.InboxEntry
		for _, item := range page.Items {
			if item.TaskID == selected.ID {
				notices = append(notices, item)
			}
		}
		return notices
	}
	var notices []tracking.InboxEntry
	until("watcher timeout inbox notice", func() bool {
		notices = inbox()
		if len(notices) > 0 && (len(notices) != 1 || !strings.Contains(notices[0].Message, "timed out")) {
			t.Fatalf("unexpected watcher notice: %+v", notices)
		}
		return len(notices) == 1
	})
	writeOnboardingFile(t, script, content+"\n# changed bytes\n")
	until("repository trust pause", func() bool {
		view := successJSON[tracking.FlowView](t, f, "flow", "show", "--project-id", owner)
		return !view.PhaseTrusted("intake")
	})
	writeOnboardingFile(t, action, "move")
	accept()
	until("explicit watcher CLI move", func() bool {
		got := current()
		return got.Phase == "done" && got.Status == tracking.StatusQueued
	})
	if got := stop(syscall.SIGTERM); got.code != 0 {
		t.Fatalf("stop: %+v", got)
	}
}
