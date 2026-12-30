package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestPhaseWatcherIntervalsAndOverlap(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	key := watcherKey{number: 1, task: "card"}
	spec := watcherSpec{interval: 5 * time.Minute}
	states := make(map[watcherKey]watcherAttempt)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var started int
	var done chan struct{}
	var child context.Context
	pass := func(offset time.Duration, want map[watcherKey]watcherSpec, count int) {
		t.Helper()
		reconcileWatchers(ctx, now.Add(offset), states, want, func(c context.Context, got watcherKey, _ watcherSpec) <-chan struct{} {
			if got != key {
				t.Fatalf("unexpected watcher %+v", got)
			}
			started++
			child, done = c, make(chan struct{})
			return done
		})
		if started != count {
			t.Fatalf("at %v launched %d times, want %d", offset, started, count)
		}
	}
	wanted := func() map[watcherKey]watcherSpec { return map[watcherKey]watcherSpec{key: spec} }
	pass(0, nil, 0)
	pass(time.Minute, wanted(), 1)
	close(done)
	pass(5*time.Minute, wanted(), 1)
	pass(6*time.Minute, wanted(), 2)
	pass(12*time.Minute, wanted(), 2)
	pass(13*time.Minute, nil, 2)
	if child.Err() != context.Canceled {
		t.Fatal("watcher was not canceled when its card left")
	}
	pass(14*time.Minute, wanted(), 2)
	close(done)
	pass(15*time.Minute, wanted(), 3)

	spec.definition.Args = []string{"new configuration"}
	pass(16*time.Minute, wanted(), 3)
	if child.Err() != context.Canceled {
		t.Fatal("old watcher still active after change")
	}
	close(done)
	pass(17*time.Minute, wanted(), 4)
	close(done)
	pass(18*time.Minute, nil, 4)
	if len(states) != 0 {
		t.Fatal("ineligible watcher kept its timer")
	}
	stop()
	pass(19*time.Minute, wanted(), 4)
}

func TestPhaseWatcherDiscovery(t *testing.T) {
	ctx := t.Context()
	f := newResourceFixture(t)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	w := autopilotWorker{Config{ConfigFile: cfg}, &Runner{resources: f.resources}}
	write := func(path, content string) {
		t.Helper()
		resourceOK(t, os.WriteFile(path, []byte(content), 0600))
	}
	write(cfg, "invalid")
	if got := w.desiredWatchers(ctx); len(got) != 0 {
		t.Fatalf("invalid settings left watchers active: %v", got)
	}
	projectSpecs := make(map[watcherKey]watcherSpec)
	w.projectWatchers(ctx, f.owner, 1, projectSpecs)
	if len(projectSpecs) != 0 {
		t.Fatal("a flow that became invalid during discovery left watchers active")
	}
	write(filepath.Join(dir, "watch"), "#!/bin/sh\nexit 0\n")
	write(cfg, `{"version":1}`)
	if got := w.desiredWatchers(ctx); len(got) != 0 {
		t.Fatalf("a project with no declared watchers selected work: %v", got)
	}
	write(cfg, fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","watchers":[{"script":"watch","interval":"5m"},{"script":"missing","interval":"1m"},{"script":"watch","interval":"1m","statuses":["complete"]},{"script":"watch","interval":"5m","timeout":"17s"}]},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, f.owner))
	if got := w.desiredWatchers(ctx); len(got) != 0 {
		t.Fatalf("unregistered checkout left watchers active: %v", got)
	}
	tree, err := project.DiscoverWorktree(ctx, f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(tree.Identity)
	resourceOK(t, err)
	for i := range tracking.DefaultPageSize + 1 {
		_, err := f.local.CreateProject(project.ID(fmt.Sprintf("%064x", i)), tracking.ProjectDraft{Name: "Paused fixture"})
		resourceOK(t, err)
	}
	view, err := resolveFlow(ctx, f.local, cfg, f.owner, "")
	resourceOK(t, err)
	for i := range tracking.DefaultPageSize + 1 {
		_, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: fmt.Sprintf("Fixture %d", i)})
		resourceOK(t, err)
	}
	if got := w.desiredWatchers(ctx); len(got) != 2*(tracking.DefaultPageSize+1) {
		t.Fatalf("watcher did not select every eligible card across pages: %d", len(got))
	} else {
		for key, spec := range got {
			wantTimeout := map[int]time.Duration{1: 30 * time.Second, 4: 17 * time.Second}
			if spec.timeout != wantTimeout[key.number] || spec.interval != 5*time.Minute || spec.script.dir != f.repo {
				t.Fatalf("unexpected watcher spec: %+v", spec)
			}
		}
	}

	moved := f.repo + "-moved"
	resourceOK(t, os.Rename(f.repo, moved))
	if got := w.desiredWatchers(ctx); len(got) != 0 {
		t.Fatal("watchers active without verified worktree")
	}
	resourceOK(t, os.Rename(moved, f.repo))
	change := store.Change{Namespace: "tracking.tasks." + string(f.owner), Key: strings.Repeat("0", 32), Value: []byte("broken")}
	resourceOK(t, f.db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
	if got := w.desiredWatchers(ctx); len(got) != 0 {
		t.Fatal("watchers active for unreadable task records")
	}
	change.Namespace, change.Key = "tracking.projects", string(f.owner)
	resourceOK(t, f.db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
	if got := w.desiredWatchers(ctx); len(got) != 0 {
		t.Fatal("watchers active for unreadable project records")
	}
}

func TestPhaseWatcherDeduplicatesFailuresAcrossRestart(t *testing.T) {
	f := newResourceFixture(t)
	task, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: "Watch a card"})
	resourceOK(t, err)
	host := localScriptHost
	silent := filepath.Join(t.TempDir(), "silent-failure")
	resourceOK(t, os.WriteFile(silent, []byte("#!/bin/sh\nexit 1\n"), 0700))
	host.executable = func() (string, error) { return silent, nil }
	key := watcherKey{phaseScriptKey{f.owner, string(task.Phase)}, 1, task.ID}
	spec := watcherSpec{script: phaseScript{key.phaseScriptKey, f.repo, f.repo, []byte("#!/bin/sh\nexit 1\n")},
		definition: flow.Watcher{Args: []string{"$task_id $phase $project_id"}}, timeout: time.Second}
	run := func(ctx context.Context) {
		t.Helper()
		w := autopilotWorker{runner: &Runner{resources: f.resources}}
		w.runWatcher(ctx, key, spec, host)
	}
	read := func() []tracking.InboxEntry {
		t.Helper()
		page, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
		resourceOK(t, err)
		return page.Items
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	run(ctx)
	if len(read()) != 0 {
		t.Fatal("normal cancellation produced an inbox failure")
	}
	run(t.Context())
	items := read()
	if len(items) != 1 || items[0].TaskID != task.ID || items[0].Kind != tracking.InboxIntegrationFailure ||
		!strings.Contains(items[0].Message, "failed") || filepath.Dir(items[0].Provenance.Reference) != key.logDirectory() {
		t.Fatalf("wrong first notice: %+v", items)
	}
	// A watcher that wrote nothing still leaves its exit status behind.
	if !strings.Contains(items[0].Message, "exit status 1") || strings.Contains(items[0].Message, "\n") {
		t.Fatalf("silent failure is not diagnosable from the notice: %q", items[0].Message)
	}
	entry := items[0]
	firstLog, err := os.ReadFile(filepath.Join(f.data, entry.Provenance.Reference))
	resourceOK(t, err)
	if !strings.Contains(string(firstLog), "failed") || !strings.Contains(string(firstLog), "exit status 1") {
		t.Fatalf("failure notice did not retain its log: %q", firstLog)
	}
	resolved, err := f.local.ResolveInboxEntry(f.owner, entry.ID, entry.Revision, tracking.InboxResolutionInput{Actor: "fixture", Disposition: tracking.InboxDismissed})
	resourceOK(t, err)
	f.reopen(t)
	run(t.Context())
	items = read()
	if len(items) != 2 || !slices.ContainsFunc(items, func(item tracking.InboxEntry) bool {
		return item.ID == resolved.ID && item.Revision == resolved.Revision && item.Resolution != nil
	}) || !slices.ContainsFunc(items, func(item tracking.InboxEntry) bool {
		return item.ID != resolved.ID && item.Resolution == nil && item.Provenance.Reference != entry.Provenance.Reference
	}) {
		t.Fatalf("repeat failure did not begin a new episode: %+v", items)
	}
	log, err := os.ReadFile(filepath.Join(f.data, entry.Provenance.Reference))
	resourceOK(t, err)
	if string(log) != string(firstLog) {
		t.Fatal("new failure overwrote the previous episode's log")
	}

	// Teardown and a failed notice cannot manufacture a card or transfer the
	// first notice to a different subject.
	key.task = tracking.TaskID(strings.Repeat("f", 32))
	run(t.Context())
	if got := read(); len(got) != 2 {
		t.Fatalf("watcher failure created a notice for a missing card: %+v", got)
	}

	key.task, key.number = task.ID, 2
	spec.timeout = 0
	run(t.Context())
	items = read()
	if len(items) != 3 || !slices.ContainsFunc(items, func(entry tracking.InboxEntry) bool {
		return entry.TaskID == task.ID && strings.Contains(entry.Message, "timed out") &&
			filepath.Dir(entry.Provenance.Reference) == key.logDirectory()
	}) {
		t.Fatalf("expired watcher did not record a timeout for its card: %+v", items)
	}
}

func TestPhaseWatcherStopsSchedulingWhenRepositoryTrustLapses(t *testing.T) {
	ctx := t.Context()
	f := newResourceFixture(t)
	tree, err := project.DiscoverWorktree(ctx, f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(tree.Identity)
	resourceOK(t, err)
	cfg := filepath.Join(t.TempDir(), "config.json")
	resourceOK(t, os.WriteFile(cfg, []byte(`{"version":1}`), 0600))
	w := autopilotWorker{Config{ConfigFile: cfg}, &Runner{resources: f.resources}}
	script := filepath.Join(f.repo, "watch")
	const original = "#!/bin/sh\nexit 0\n"
	resourceOK(t, os.WriteFile(script, []byte(original), 0600))
	resourceOK(t, os.WriteFile(filepath.Join(f.repo, flow.RepositoryFile),
		[]byte(`{"phases":[{"name":"observe","watchers":[{"script":"watch","interval":"5m"}]}],"done":"observe"}`), 0600))
	accept := func() tracking.FlowView {
		t.Helper()
		view, err := resolveFlow(ctx, f.local, cfg, f.owner, "")
		resourceOK(t, err)
		if view.Repository == nil {
			t.Fatal("repository candidate missing")
		}
		view, err = resolveFlow(ctx, f.local, cfg, f.owner, view.Repository.Digest)
		resourceOK(t, err)
		return view
	}
	view := accept()
	task, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Observe this card"})
	resourceOK(t, err)
	key := watcherKey{phaseScriptKey{f.owner, "observe"}, 1, task.ID}
	requireScript := func() {
		t.Helper()
		if got := w.desiredWatchers(ctx); len(got) != 1 || string(got[key].script.content) != original {
			t.Fatalf("accepted watcher missing: %+v", got)
		}
	}
	requireScript()
	resourceOK(t, os.WriteFile(script, []byte(original+"# edited\n"), 0600))
	if got := w.desiredWatchers(ctx); len(got) != 0 {
		t.Fatalf("trust lapse left a watcher eligible: %+v", got)
	}
	resourceOK(t, os.WriteFile(script, []byte(original), 0600))
	if got := w.desiredWatchers(ctx); len(got) != 0 {
		t.Fatalf("restoring bytes cleared the trust pause: %+v", got)
	}
	accept()
	requireScript()
}

func TestCorrectionWatcherLogPublishFailureDoesNotCreateNotice(t *testing.T) {
	f := newResourceFixture(t)
	task, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: "Watch"})
	resourceOK(t, err)
	key := watcherKey{phaseScriptKey{f.owner, "backlog"}, 1, task.ID}
	w := autopilotWorker{runner: &Runner{resources: f.resources}}
	dir := key.logDirectory()
	absolute := filepath.Join(f.data, dir)
	badParent := filepath.Join(f.data, "regular")
	resourceOK(t, os.WriteFile(badParent, nil, 0600))
	if err := w.recordWatcherFailure(key, dir, badParent, "failure", nil); err == nil {
		t.Fatal("recorded a log in a regular file")
	}

	create := createDiagnosticLog
	defer func() { createDiagnosticLog = create }()
	createDiagnosticLog = func(string, string) (*os.File, error) { return nil, os.ErrPermission }
	resourceError(t, w.recordWatcherFailure(key, dir, absolute, "failure", nil), os.ErrPermission)
	createDiagnosticLog = func(path, pattern string) (*os.File, error) {
		file, err := create(path, pattern)
		if err == nil {
			err = file.Close()
		}
		return file, err
	}
	resourceError(t, w.recordWatcherFailure(key, dir, absolute, "failure", []byte("bounded output")), os.ErrClosed)
	page, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
	resourceOK(t, err)
	if len(page.Items) != 0 {
		t.Fatal("published a notice before a log was committed")
	}
}
