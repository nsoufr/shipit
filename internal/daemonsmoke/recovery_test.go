package daemonsmoke

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestExecutionRecoverySmoke(t *testing.T) {
	root, err := os.MkdirTemp("", "srs-")
	check(t, err)
	t.Cleanup(func() { check(t, os.RemoveAll(root)) })
	root, err = filepath.EvalSymlinks(root)
	check(t, err)
	data, runtime := filepath.Join(root, "data"), filepath.Join(root, "run")
	path := filepath.Join(data, "shipit.db")
	check(t, os.Mkdir(data, 0700))
	settingsPath := filepath.Join(root, "settings.json")
	check(t, os.WriteFile(settingsPath, []byte(`{"version":1,"backend":"todoist","global_concurrency":3}`), 0600))
	settings, err := config.Load(settingsPath)
	check(t, err)
	at := time.Date(2026, 7, 5, 14, 13, 12, 113, time.UTC)
	clock := func() time.Time { return at }
	db, err := store.Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, db.Close()) })
	local := tracking.NewLocal(db, clock)
	projectID := project.ID("0000000000000000000000000000000000000000000000000000000000000001")
	_, err = local.CreateProject(projectID, tracking.ProjectDraft{Name: "synthetic"})
	check(t, err)
	control, err := local.EnableProjectExecution(projectID, 0, "operator")
	check(t, err)

	var tasks []tracking.Task
	var claims []tracking.Reservation
	var runs []tracking.Run
	for index, title := range []string{"unbound", "prepared", "intended"} {
		task, err := local.CreateTask(projectID, tracking.NewTask{Title: title, OriginalReport: "synthetic"})
		check(t, err)
		tasks = append(tasks, task)
		claim, err := local.Reservations(settings).Reserve(projectID, task.ID, task.Revision)
		check(t, err)
		claims = append(claims, claim)
		if index != 0 {
			run, err := local.BindRun(projectID, claim.ID, claim.Revision)
			check(t, err)
			runs = append(runs, run)
		}
	}
	intent, grant, err := local.RecordLaunchIntent(projectID, runs[1].ID, runs[1].Revision, nil)
	check(t, err)
	if !grant {
		t.Fatal("fixture did not cross launch intent")
	}
	if _, err := local.PauseProjectExecution(projectID, control.Revision, "operator"); err != nil {
		t.Fatal(err)
	}
	check(t, db.Close())

	boot := func() {
		t.Helper()
		daemon := process(t, data, runtime)
		daemon.ready(t, runtime)
		check(t, daemon.stdin.Close())
		check(t, daemon.wait(t))
	}
	boot()
	reopened, err := store.Open(path)
	check(t, err)
	t.Cleanup(func() { check(t, reopened.Close()) })
	local = tracking.NewLocal(reopened, clock)
	for index, task := range tasks {
		current, err := local.GetTask(projectID, task.ID)
		check(t, err)
		if current.Revision != task.Revision || current.Phase != task.Phase || current.Status != task.Status {
			t.Fatalf("recovery changed task %s: %+v", task.Title, current)
		}
		active, err := local.Reservations(settings).ActiveForTask(projectID, task.ID)
		if index < 2 {
			if !errors.Is(err, tracking.ErrNotFound) {
				t.Errorf("%s active claim = %+v, error %v", task.Title, active, err)
			}
		} else if err != nil || active != claims[index] {
			t.Errorf("uncertain run lost its exact claim: %+v, error %v", active, err)
		}
	}
	inbox, err := local.ListInboxEntries(projectID, tracking.InboxFilter{}, tracking.PageRequest{})
	check(t, err)
	if len(inbox.Items) != 1 || inbox.Items[0].Kind != tracking.InboxInterruptedRun ||
		inbox.Items[0].TaskID != tasks[2].ID || inbox.Items[0].ActionHint == "" {
		t.Fatalf("interrupted run %s inbox = %+v", intent.ID, inbox)
	}
	entry := inbox.Items[0]
	resolved, err := local.ResolveInboxEntry(projectID, entry.ID, entry.Revision,
		tracking.InboxResolutionInput{Actor: "operator", Disposition: tracking.InboxAcknowledged})
	check(t, err)
	before, err := reopened.Events(0, 100)
	check(t, err)
	check(t, reopened.Close())

	boot()
	restarted, err := store.Open(path)
	check(t, err)
	defer restarted.Close()
	local = tracking.NewLocal(restarted, clock)
	inbox, err = local.ListInboxEntries(projectID, tracking.InboxFilter{}, tracking.PageRequest{})
	check(t, err)
	events, err := restarted.Events(0, 100)
	check(t, err)
	retained, err := local.Reservations(settings).ActiveForTask(projectID, tasks[2].ID)
	check(t, err)
	if len(inbox.Items) != 1 || inbox.Items[0].ID != resolved.ID ||
		inbox.Items[0].Revision != resolved.Revision || inbox.Items[0].Resolution == nil ||
		len(events) != len(before) || retained != claims[2] {
		t.Fatalf("repeated startup changed durable recovery: %+v, %+v, %d -> %d", inbox, retained, len(before), len(events))
	}
	t.Log("independent daemon starts released unbound/prepared slots, retained intended capacity, and preserved the resolved interrupted-run inbox")
}
