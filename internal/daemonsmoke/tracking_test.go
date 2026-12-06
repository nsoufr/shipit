package daemonsmoke

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestDaemonTrackingSmoke(t *testing.T) {
	root, err := os.MkdirTemp("", "sdt-")
	check(t, err)
	t.Cleanup(func() { check(t, os.RemoveAll(root)) })
	root, err = filepath.EvalSymlinks(root)
	check(t, err)
	data, runtime := filepath.Join(root, "data"), filepath.Join(root, "run")
	first := process(t, data, runtime)
	first.ready(t, runtime)
	client := daemon.Client{RuntimeDir: runtime}
	ctx := t.Context()
	ownerID, otherID := project.ID(strings.Repeat("a", 64)), project.ID(strings.Repeat("b", 64))

	empty, err := client.ListProjects(ctx, tracking.PageRequest{})
	check(t, err)
	if empty.Items == nil || len(empty.Items) != 0 || empty.NextCursor != "" {
		t.Fatalf("initial projects = %+v", empty)
	}
	ownerProject, err := client.CreateProject(ctx, ownerID, tracking.ProjectDraft{Name: "Synthetic tracker"})
	check(t, err)
	otherProject, err := client.CreateProject(ctx, otherID, tracking.ProjectDraft{Name: "Second tracker"})
	check(t, err)
	ownerProject, err = client.UpdateProject(ctx, ownerID, ownerProject.Revision, tracking.ProjectDraft{Name: "Renamed tracker", Description: "Synthetic scope"})
	check(t, err)
	page, err := client.ListProjects(ctx, tracking.PageRequest{Limit: 1})
	check(t, err)
	next, err := client.ListProjects(ctx, tracking.PageRequest{Cursor: page.NextCursor, Limit: 2})
	check(t, err)
	if !reflect.DeepEqual(page.Items, []tracking.Project{ownerProject}) || page.NextCursor == "" ||
		!reflect.DeepEqual(next.Items, []tracking.Project{otherProject}) || next.NextCursor != "" {
		t.Fatalf("unexpected project pages: %+v, %+v", page, next)
	}
	if _, err := client.UpdateProject(ctx, ownerID, 1, tracking.ProjectDraft{Name: "Stale name"}); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale project update = %v", err)
	}

	report := strings.Repeat("First observations é\n", 512)
	task, err := client.CreateTask(ctx, ownerID, tracking.NewTask{Title: "Synthetic issue", OriginalReport: report, Labels: []string{"Backend", "customer"}})
	check(t, err)
	if task.OriginalReport != report || task.Description != report || task.Priority != tracking.P4 ||
		task.Phase != tracking.PhaseBacklog || task.Status != tracking.StatusQueued || len(task.ID) != 32 ||
		!reflect.DeepEqual(task.Labels, []string{"Backend", "customer"}) {
		t.Fatalf("create failed to preserve task intake metadata for %q", task.ID)
	}
	task.Labels[0] = "local mutation"
	reread, err := client.GetTask(ctx, ownerID, task.ID)
	check(t, err)
	if !reflect.DeepEqual(reread.Labels, []string{"Backend", "customer"}) {
		t.Fatalf("client mutation changed stored labels: %v", reread.Labels)
	}
	_, err = client.GetTask(ctx, otherID, task.ID)
	if !errors.Is(err, tracking.ErrNotFound) {
		t.Fatalf("cross-project lookup = %v", err)
	}
	second, err := client.CreateTask(ctx, ownerID, tracking.NewTask{Title: "Second issue"})
	check(t, err)
	taskPage, err := client.ListTasks(ctx, ownerID, tracking.PageRequest{Limit: 1})
	check(t, err)
	lastPage, err := client.ListTasks(ctx, ownerID, tracking.PageRequest{Cursor: taskPage.NextCursor})
	check(t, err)
	if len(taskPage.Items) != 1 || taskPage.NextCursor == "" || len(lastPage.Items) != 1 || lastPage.NextCursor != "" ||
		taskPage.Items[0].ID != min(task.ID, second.ID) || lastPage.Items[0].ID != max(task.ID, second.ID) {
		t.Fatal("project-scoped task pages did not enumerate tasks in ID order")
	}
	_, err = client.ListTasks(ctx, otherID, tracking.PageRequest{Cursor: taskPage.NextCursor})
	if !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("cross-project cursor = %v", err)
	}

	// Both writers use the revision from the same read.
	type write struct {
		task tracking.Task
		err  error
	}
	updates := make(chan write, 2)
	startWrites := make(chan struct{})
	for _, title := range []string{"First edit", "Second edit"} {
		go func() {
			<-startWrites
			v, err := client.UpdateTask(ctx, ownerID, task.ID, task.Revision, tracking.TaskDraft{Title: title, Priority: tracking.P1})
			updates <- write{v, err}
		}()
	}
	close(startWrites)
	a, b := <-updates, <-updates
	if a.err != nil {
		a, b = b, a
	}
	check(t, a.err)
	if !errors.Is(b.err, tracking.ErrConflict) || a.task.Revision != 2 || a.task.OriginalReport != report ||
		a.task.Description != "" || a.task.Priority != tracking.P1 || !a.task.CreatedAt.Equal(task.CreatedAt) {
		t.Fatal("concurrent update failed to enforce one accepted revision and preserve the original report")
	}
	t.Log("typed socket calls preserved intake, revision checks, scoped pagination and independent results")

	proxyRuntime := filepath.Join(root, "proxy")
	check(t, os.Mkdir(proxyRuntime, 0700))
	proxy, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(proxyRuntime, "shipit.sock"), Net: "unix"})
	check(t, err)
	defer proxy.Close()
	check(t, os.Chmod(proxy.Addr().String(), 0600))
	check(t, proxy.SetDeadline(time.Now().Add(2*time.Second)))
	relayed := make(chan error, 1)
	go func() { relayed <- hideTrackingReply(proxy, filepath.Join(runtime, "shipit.sock")) }()
	_, err = (daemon.Client{RuntimeDir: proxyRuntime}).UpdateTask(ctx, ownerID, task.ID, a.task.Revision, tracking.TaskDraft{Title: "Committed despite lost reply"})
	if !errors.Is(err, daemon.ErrUncertainWrite) || !errors.Is(err, daemon.ErrUnavailable) {
		t.Fatalf("lost write reply = %v", err)
	}
	check(t, <-relayed)
	check(t, proxy.SetDeadline(time.Now().Add(50*time.Millisecond)))
	retry, err := proxy.AcceptUnix()
	if err == nil {
		retry.Close()
		t.Fatal("client automatically retried after losing a mutation reply")
	}
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("listen for retry: %v", err)
	}
	t.Log("a Unix proxy dropped a committed update response and the client reported uncertainty without retrying")

	check(t, first.cmd.Process.Kill())
	if err := first.wait(t); err == nil {
		t.Fatal("crash fixture exited successfully")
	}
	restarted := process(t, data, runtime)
	restarted.ready(t, runtime)
	persistedProject, err := client.GetProject(ctx, ownerID)
	check(t, err)
	persistedTask, err := client.GetTask(ctx, ownerID, task.ID)
	check(t, err)
	if persistedProject != ownerProject || persistedTask.Revision != 3 || persistedTask.Title != "Committed despite lost reply" ||
		persistedTask.OriginalReport != report || persistedTask.ID != task.ID {
		t.Fatal("restarted daemon did not retain the committed project and task")
	}
	check(t, restarted.stdin.Close())
	check(t, restarted.wait(t))
	db, err := store.Open(filepath.Join(data, "shipit.db"))
	check(t, err)
	defer db.Close()
	events, err := db.Events(0, 20)
	check(t, err)
	if len(events) != 7 {
		t.Fatalf("expected seven committed audit entries, got %d", len(events))
	}
	var audit tracking.AuditEvent
	check(t, json.Unmarshal(events[6].Data, &audit))
	if events[6].Namespace != "tracking" || audit.Kind != "task.updated" || audit.TaskID != task.ID || audit.Revision != 3 {
		t.Fatalf("reconciled mutation lacks its audit event: %+v", audit)
	}
	t.Log("restart recovered committed records and exactly one event for each accepted write")
}

func hideTrackingReply(proxy *net.UnixListener, target string) error {
	conn, err := proxy.AcceptUnix()
	if err != nil {
		return err
	}
	defer conn.Close()
	deadline := time.Now().Add(2 * time.Second)
	_ = conn.SetDeadline(deadline)
	frame, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return err
	}
	upstream, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: target, Net: "unix"})
	if err != nil {
		return err
	}
	defer upstream.Close()
	_ = upstream.SetDeadline(deadline)
	if _, err = upstream.Write(frame); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, upstream)
	return err
}
