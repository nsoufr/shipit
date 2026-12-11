package todoist

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTodoistInitialSyncPreservesLegacyPlacement(t *testing.T) {
	b, row, raw := backendFixture(t)
	row.ScanCursor = ""
	checkBackend(t, b.saveConnection(raw, row, "fixture-first-pull"))
	legacy := changeFixtureTask(t, fixtureRemote("legacy-task", row.RemoteProject, "", false), "section_id", "qa")
	legacy = changeFixtureTask(t, legacy, "labels", []string{"legacy-user-label"})
	legacy = changeFixtureTask(t, legacy, "description", "Original report https://example.invalid/report")
	projectNote := jsontext.Value(`{"id":"project-note","project_id":"remote-project","content":"Legacy board note","is_deleted":false}`)
	note := jsontext.Value(`{"id":"legacy-note","item_id":"legacy-task","posted_uid":"legacy-author","content":"Historical evidence https://example.invalid/evidence","is_deleted":false}`)
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sync":
			if err := r.ParseForm(); err != nil || r.Form.Get("commands") != "" || r.Form.Get("sync_token") != "*" {
				t.Errorf("unexpected provider mutation or Sync cursor: %v", err)
				http.Error(w, "unexpected fixture request", http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprintf(w, `{"sync_token":"legacy-snapshot","full_sync":true,"projects":[{"id":"remote-project","name":"Fixture","is_deleted":false}],"sections":[{"id":"qa","project_id":"remote-project","name":"QA","is_deleted":false,"is_archived":false}],"items":[%s],"notes":[%s],"project_notes":[%s]}`, legacy, note, projectNote)
		case "/api/v1/tasks/legacy-task":
			_, _ = w.Write(legacy)
		case "/api/v1/tasks":
			_, _ = fmt.Fprintf(w, `{"results":[%s],"next_cursor":null}`, legacy)
		default:
			t.Errorf("unexpected fixture endpoint: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	for range 15 {
		var err error
		row, raw, err = b.readConnection(row.Project)
		checkBackend(t, err)
		if row.Active != "" {
			op, _, err := readRow[operation](b.db, row.journalNamespace(), row.Active)
			checkBackend(t, err)
			t.Fatalf("initial scan journaled provider writes to %q: %+v", op.Position.Section, op.Entries)
		}
		if row.Token != "" && row.ScanCursor == "" {
			link, _, err := b.taskByRemote(row, "legacy-task")
			checkBackend(t, err)
			task, err := b.local.GetTask(row.Project, link.Local)
			checkBackend(t, err)
			comments, err := b.local.ListComments(row.Project, task.ID, tracking.PageRequest{})
			checkBackend(t, err)
			if task.Phase != tracking.PhaseBacklog || task.Status != tracking.StatusQueued ||
				task.OriginalReport != "Original report https://example.invalid/report" || !slices.Equal(task.Labels, []string{"legacy-user-label"}) ||
				link.Position.Section != "qa" || len(comments.Items) != 1 || comments.Items[0].Provenance.Author != "legacy-author" ||
				comments.Items[0].Body != "Historical evidence https://example.invalid/evidence" {
				t.Fatalf("legacy task or original evidence changed: %+v %+v %+v", task, link, comments)
			}
			if path := os.Getenv("SHIPIT_TASK45_AUDIT_SNAPSHOT"); path != "" {
				updated := changeFixtureTask(t, note, "content", "Edited historical evidence")
				info, err := identity(updated)
				checkBackend(t, err)
				write, err := b.observeNote(row, info, updated)
				checkBackend(t, err)
				checkBackend(t, b.commit(row, "fixture-note-update", write))
				checkBackend(t, b.db.Backup(path))
			}
			return
		}
		checkBackend(t, b.reconcile(t.Context(), client, row, raw))
	}
	t.Fatal("initial Sync and export scan did not finish")
}

func TestTodoistPlacementHoldSurvivesRestartAndFencesDecisions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cutover.db")
	b, row, _ := backendFixtureAt(t, path)
	wire := changeFixtureTask(t, fixtureRemote("historical", row.RemoteProject, "", false), "section_id", "unmapped-legacy")
	commitTaskDelta(t, b, row.Project, wire)
	link, _, err := b.taskByRemote(row, "historical")
	checkBackend(t, err)

	_, err = b.local.EnableProjectExecution(row.Project, 0, "fixture-operator")
	checkBackend(t, err)
	inspect := func(want tracking.EligibilityReason) {
		t.Helper()
		snapshot, err := b.local.Eligibility(nil).InspectTask(row.Project, link.Local)
		checkBackend(t, err)
		if snapshot.Reason != want {
			t.Fatalf("historical eligibility = %s, want %s", snapshot.Reason, want)
		}
	}
	inspect(tracking.EligibilityTodoistPlacement)
	settings, err := config.Load(filepath.Join(t.TempDir(), "config.json"))
	checkBackend(t, err)
	reservations := b.local.Reservations(settings)
	if claim, selected, err := reservations.SelectAndReserve(row.Project, nil); err != nil || selected {
		t.Fatalf("held report acquired a scheduler claim: %+v %t %v", claim, selected, err)
	}

	scan := func() {
		t.Helper()
		for range 12 {
			row, raw, err := b.readConnection(row.Project)
			checkBackend(t, err)
			if row.Active != "" {
				t.Fatalf("hold unexpectedly journaled write %s", row.Active)
			}
			if row.ScanCursor == "" {
				return
			}
			checkBackend(t, b.export(t.Context(), nil, row, raw))
		}
		t.Fatal("hold stalled the export scan")
	}
	getIssue := func() Issue {
		t.Helper()
		issues, _, err := b.Issues(row.Project, "")
		checkBackend(t, err)
		for _, issue := range issues {
			if issue.Task == link.Local && issue.Reason == conflictInitialPlacement {
				return issue
			}
		}
		t.Fatalf("hold has no inspectable issue: %+v", issues)
		return Issue{}
	}
	scan()
	first := getIssue()
	if first.Remote != link.Remote || first.Placement == nil || first.Placement.Section != "unmapped-legacy" || first.Inbox == "" {
		t.Fatalf("issue lost provider placement or inbox reference: %+v", first)
	}
	if err := b.Resolve(row.Project, first.ID, first.Version, "adopt-content"); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("adopting content released the hold: %v", err)
	}
	checkBackend(t, b.Resolve(row.Project, first.ID, first.Version, "acknowledge"))
	ack := getIssue()
	inspect(tracking.EligibilityTodoistPlacement)

	checkBackend(t, b.db.Close())
	reopened, err := store.Open(path)
	checkBackend(t, err)
	t.Cleanup(func() { checkBackend(t, reopened.Close()) })
	b = NewBackend(reopened, tracking.NewLocal(reopened, b.now), nil, b.now, nil)
	commitTaskDelta(t, b, row.Project, wire)
	scan()
	repeated := getIssue()
	if repeated.Version != ack.Version || repeated.Decision != "acknowledge" || repeated.Inbox != ack.Inbox {
		t.Fatalf("identical observation changed decision across restart: %+v -> %+v", ack, repeated)
	}
	inspect(tracking.EligibilityTodoistPlacement)

	normal := importFixtureTask(t, b, row, fixtureRemote("ordinary-backlog", row.RemoteProject, "", false))
	task, err := b.local.GetTask(row.Project, link.Local)
	checkBackend(t, err)
	draft := localDraft(task)
	draft.Title = "Current local title"
	_, err = b.local.UpdateTask(row.Project, task.ID, task.Revision, draft)
	checkBackend(t, err)
	if err := b.Resolve(row.Project, ack.ID, ack.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale local revision released the hold: %v", err)
	}
	revised := getIssue()
	checkBackend(t, b.local.AttachTask(row.Project, normal.Local, link.Local))
	if err := b.Resolve(row.Project, revised.ID, revised.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale graph released the hold: %v", err)
	}
	checkBackend(t, b.local.DetachTask(row.Project, normal.Local, link.Local))
	revised = getIssue()
	if err := b.Resolve(row.Project, revised.ID, revised.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale detached graph released the hold: %v", err)
	}
	revised = getIssue()
	latest := changeFixtureTask(t, wire, "section_id", "another-legacy-section")
	before, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	checkBackend(t, b.stageChanges(before, raw, delta{Token: "pending-observation", Tasks: []jsontext.Value{latest}}))
	if err := b.Resolve(row.Project, revised.ID, revised.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("pending provider observation released the hold: %v", err)
	}
	before, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	checkBackend(t, b.applyPending(before, raw))
	if err := b.Resolve(row.Project, revised.ID, revised.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("stale provider observation released the hold: %v", err)
	}
	scan()
	current := getIssue()
	if current.Version <= revised.Version || current.Placement.Section != "another-legacy-section" {
		t.Fatalf("issue did not refresh against current provider placement: %+v", current)
	}
	inspect(tracking.EligibilityTodoistPlacement)
	claim, selected, err := b.local.Reservations(settings).SelectAndReserve(row.Project, nil)
	checkBackend(t, err)
	if !selected || claim.TaskID != normal.Local {
		t.Fatalf("hold blocked ordinary Backlog: %+v %t", claim, selected)
	}

	checkBackend(t, b.Unbind(row.Project, row.Generation))
	inspect(tracking.EligibilityTodoistPlacement)
	checkBackend(t, b.Bind(row.Project, row.Setup))
	rebound, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if err := b.Resolve(row.Project, current.ID, current.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("old generation released the hold: %v", err)
	}
	// Model the existing successful verification boundary with the same
	// project and account before replaying its durable provider identities.
	rebound.Ready, rebound.Account = true, row.Account
	checkBackend(t, b.saveConnection(raw, rebound, "test-reverified"))
	commitTaskDelta(t, b, row.Project)
	scan()
	currentIssue := func() Issue {
		t.Helper()
		issues, _, err := b.Issues(row.Project, "")
		checkBackend(t, err)
		for _, issue := range issues {
			if issue.Task == link.Local && issue.Generation == rebound.Generation && issue.Reason == conflictInitialPlacement {
				return issue
			}
		}
		t.Fatalf("same provider identity lost on rebind: %+v", issues)
		return Issue{}
	}
	stale := currentIssue()
	if err := b.Resolve(row.Project, stale.ID, stale.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("a new generation released an unobserved task: %v", err)
	}
	commitTaskDelta(t, b, row.Project, latest)
	scan()
	replacement := currentIssue()

	checkBackend(t, b.Resolve(row.Project, replacement.ID, replacement.Version, "acknowledge"))
	checkBackend(t, b.Resolve(row.Project, replacement.ID, replacement.Version+1, "project-local"))
	inspect(tracking.EligibilityReady)

	bound, _, err := b.taskByLocal(rebound, link.Local)
	checkBackend(t, err)
	if string(bound.First) != string(wire) || string(bound.Latest) != string(latest) || bound.Remote != link.Remote {
		t.Fatalf("deciding projection overwrote imported evidence: %+v", bound)
	}
	checkBackend(t, b.Request(row.Project, false))
	rebound, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	// The authorized projection remains journaled through the normal preflight.
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tasks/historical":
			_, _ = w.Write(latest)
		case "/api/v1/tasks":
			_, _ = fmt.Fprintf(w, `{"results":[%s],"next_cursor":null}`, latest)
		default:
			t.Errorf("unexpected post-decision endpoint: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	})
	task, graph, checks, err := b.local.TodoistTaskSource(row.Project, link.Local)
	checkBackend(t, err)
	planned, err := b.exportTask(t.Context(), client, rebound, raw, task, graph, bound, checks)
	checkBackend(t, err)
	after, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if !planned || after.Active == "" {
		t.Fatalf("explicit reconciliation did not restore normal projection: %+v", after)
	}
}

func TestTodoistInitialPlacementInheritsNativeAncestors(t *testing.T) {
	b, row, _ := backendFixture(t)
	root := changeFixtureTask(t, fixtureRemote("legacy-parent", row.RemoteProject, "", false), "section_id", "ship")
	child := changeFixtureTask(t, fixtureRemote("native-child", row.RemoteProject, "legacy-parent", false), "section_id", nil)
	nested := changeFixtureTask(t, fixtureRemote("native-nested", row.RemoteProject, "native-child", false), "section_id", nil)
	unsectioned := changeFixtureTask(t, fixtureRemote("unsectioned", row.RemoteProject, "", false), "section_id", nil)
	backlog := fixtureRemote("backlog-parent", row.RemoteProject, "", false)
	backlogChild := changeFixtureTask(t, fixtureRemote("backlog-child", row.RemoteProject, "backlog-parent", false), "section_id", nil)
	commitTaskDelta(t, b, row.Project, nested, child, root, unsectioned, backlogChild, backlog)
	_, err := b.local.EnableProjectExecution(row.Project, 0, "fixture-operator")
	checkBackend(t, err)
	for _, pair := range []struct {
		remote, parent ResourceID
		want           tracking.EligibilityReason
	}{
		{"legacy-parent", "", tracking.EligibilityTodoistPlacement},
		{"native-child", "legacy-parent", tracking.EligibilityTodoistPlacement},
		{"native-nested", "native-child", tracking.EligibilityTodoistPlacement},
		{"unsectioned", "", tracking.EligibilityReady},
		{"backlog-child", "backlog-parent", tracking.EligibilityReady},
	} {
		link, _, err := b.taskByRemote(row, pair.remote)
		checkBackend(t, err)
		parent, _, err := b.taskByRemote(row, pair.parent)
		checkBackend(t, err)
		task, err := b.local.Eligibility(nil).InspectTask(row.Project, link.Local)
		checkBackend(t, err)
		graph, err := b.local.GetTaskRelationships(row.Project, link.Local)
		checkBackend(t, err)
		if task.Reason != pair.want || graph.ParentID != parent.Local || link.Position.Parent != pair.parent ||
			pair.parent != "" && link.Position.Section != "" || task.Task.Plan != (tracking.PlanVersion{}) || task.Task.PR != (tracking.PRRevision{}) {
			t.Fatalf("unexpected legacy child state for %s: %+v %+v %+v", pair.remote, task, graph, link)
		}
	}
}

func TestTodoistInitialPlacementCannotResolveKnownLifecycleChange(t *testing.T) {
	b, row, _ := backendFixture(t)
	advanced := changeFixtureTask(t, fixtureRemote("left-project", row.RemoteProject, "", false), "section_id", "shaping")
	commitTaskDelta(t, b, row.Project, advanced)
	row, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	checkBackend(t, b.export(t.Context(), nil, row, raw))
	issues, _, err := b.Issues(row.Project, "")
	checkBackend(t, err)
	if len(issues) != 1 || issues[0].Reason != conflictInitialPlacement {
		t.Fatalf("missing initial placement issue: %+v", issues)
	}
	issue := issues[0]
	moved := changeFixtureTask(t, advanced, "project_id", "other-project")
	commitTaskDelta(t, b, row.Project, moved)
	if err := b.Resolve(row.Project, issue.ID, issue.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("moved task released from hold: %v", err)
	}
	hold, err := b.db.Get(tracking.TodoistPlacementHoldNamespace, string(issue.Task))
	checkBackend(t, err)
	if string(hold) != row.Generation {
		t.Fatalf("lifecycle conflict lost hold %q", hold)
	}
}

func TestTodoistInitialPlacementRejectsUnverifiedNativeAncestry(t *testing.T) {
	b, row, raw := backendFixture(t)
	parentWire := changeFixtureTask(t, fixtureRemote("unsectioned-parent", row.RemoteProject, "", false), "section_id", nil)
	parent := importFixtureTask(t, b, row, parentWire)
	for _, target := range []ResourceID{"missing-parent", parent.Remote} {
		_, prior, err := b.taskByRemote(row, parent.Remote)
		checkBackend(t, err)
		parent.Position.Parent = target
		parent.Latest = changeFixtureTask(t, parentWire, "parent_id", target)
		var write tracking.TodoistReplicaChange
		checkBackend(t, b.bindIdentity(row, "task", string(parent.Local), parent.Remote, parent, prior, &write))
		checkBackend(t, b.commit(row, "fixture-corrupt-ancestry", write))
		child := changeFixtureTask(t, fixtureRemote("child-with-bad-ancestry", row.RemoteProject, parent.Remote, false), "section_id", nil)
		id, err := identity(child)
		checkBackend(t, err)
		if _, err := b.observeTask(row, id, child); !errors.Is(err, ErrProtocol) {
			t.Fatalf("unverified ancestor %q invented placement: %v", target, err)
		}
	}
	contradictory := parent
	contradictory.Latest = parentWire
	if _, err := b.nativeIntakeSection(row, contradictory); !errors.Is(err, ErrProtocol) {
		t.Fatalf("conflicting parent evidence invented placement: %v", err)
	}
	task, graph, checks, err := b.local.TodoistTaskSource(row.Project, parent.Local)
	checkBackend(t, err)
	checkBackend(t, b.db.Close())
	if _, err := b.nativeIntakeSection(row, parent); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("unreadable ancestor was treated as ordinary intake: %v", err)
	}
	if planned, err := b.exportTask(t.Context(), nil, row, raw, task, graph, parent, checks); planned || !errors.Is(err, store.ErrClosed) {
		t.Fatalf("unreadable hold let export proceed: %t %v", planned, err)
	}
}

func TestTodoistInitialPlacementKeepsHoldWhenIssueCannotBeRead(t *testing.T) {
	b, row, _ := backendFixture(t)
	legacy := changeFixtureTask(t, fixtureRemote("held-with-damaged-issue", row.RemoteProject, "", false), "section_id", "qa")
	commitTaskDelta(t, b, row.Project, legacy)
	link, _, err := b.taskByRemote(row, "held-with-damaged-issue")
	checkBackend(t, err)
	checkBackend(t, b.db.Write([]store.Change{{
		Namespace: row.issueNamespace(), Key: taskIssueID(row, link.Local, conflictInitialPlacement), Value: []byte(`"damaged"`),
	}}, []store.NewEvent{{Namespace: syncEvents, Data: []byte(`{}`)}}))
	row, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if err := b.export(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("corrupt issue permitted projection past the hold: %v", err)
	}
	after, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if after.Active != "" || after.ScanCursor != row.ScanCursor {
		t.Fatalf("failed hold inspection advanced export: %+v", after)
	}
}

func TestTodoistInitialPlacementUsesLatestNativeParentSection(t *testing.T) {
	b, row, _ := backendFixture(t)
	parent := fixtureRemote("existing-native-parent", row.RemoteProject, "", false)
	commitTaskDelta(t, b, row.Project, parent)
	moved := changeFixtureTask(t, parent, "section_id", "qa")
	child := changeFixtureTask(t, fixtureRemote("new-native-child", row.RemoteProject, "existing-native-parent", false), "section_id", nil)
	commitTaskDelta(t, b, row.Project, child, moved)
	link, _, err := b.taskByRemote(row, "new-native-child")
	checkBackend(t, err)
	_, err = b.local.EnableProjectExecution(row.Project, 0, "fixture-operator")
	checkBackend(t, err)
	snapshot, err := b.local.Eligibility(nil).InspectTask(row.Project, link.Local)
	checkBackend(t, err)
	if snapshot.Reason != tracking.EligibilityTodoistPlacement || link.Position.Parent != "existing-native-parent" || link.Position.Section != "" {
		t.Fatalf("child of observed advanced native parent lost protection: eligibility=%s placement=%+v", snapshot.Reason, link.Position)
	}
}

func TestTodoistHeldTaskWithoutIdentityOnReplacementBoard(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replacement-board.db")
	b, original, _ := backendFixtureAt(t, path)
	wire := changeFixtureTask(t, fixtureRemote("old-board-task", original.RemoteProject, "", false), "section_id", "qa")
	commitTaskDelta(t, b, original.Project, wire)
	link, _, err := b.taskByRemote(original, "old-board-task")
	checkBackend(t, err)
	row, raw, err := b.readConnection(original.Project)
	checkBackend(t, err)
	checkBackend(t, b.export(t.Context(), nil, row, raw))
	issues, _, err := b.Issues(original.Project, "")
	checkBackend(t, err)
	if len(issues) != 1 || issues[0].Placement == nil || issues[0].Placement.Project != original.RemoteProject {
		t.Fatalf("original placement missing: %+v", issues)
	}
	history := issues[0]
	_, err = b.local.EnableProjectExecution(original.Project, 0, "fixture-operator")
	checkBackend(t, err)
	checkBackend(t, b.Unbind(original.Project, original.Generation))
	setup := original.Setup
	setup.RemoteProject = "replacement-board"
	checkBackend(t, b.Bind(original.Project, setup))
	row, raw, err = b.readConnection(original.Project)
	checkBackend(t, err)
	row.Ready, row.Account = true, original.Account
	checkBackend(t, b.saveConnection(raw, row, "test-reverified-other-board"))
	commitTaskDelta(t, b, original.Project)

	scan := func() {
		t.Helper()
		for range 3 {
			row, raw, err = b.readConnection(original.Project)
			checkBackend(t, err)
			if row.Active != "" || row.Blocked != "" {
				t.Fatalf("held task planned provider writes on replacement board: %+v", row)
			}
			if row.ScanCursor == "" {
				return
			}
			checkBackend(t, b.export(t.Context(), nil, row, raw))
		}
		t.Fatal("held task stopped the replacement board scan")
	}
	scan()
	checkBackend(t, b.db.Close())
	reopened, err := store.Open(path)
	checkBackend(t, err)
	t.Cleanup(func() { checkBackend(t, reopened.Close()) })
	b = NewBackend(reopened, tracking.NewLocal(reopened, b.now), nil, b.now, nil)

	issues, _, err = b.Issues(original.Project, "")
	checkBackend(t, err)
	if len(issues) != 2 {
		t.Fatalf("expected historical issue and replacement-board notice: %+v", issues)
	}
	var notice Issue
	for _, issue := range issues {
		if issue.ID == history.ID {
			if issue.Generation != original.Generation || issue.Remote != link.Remote || issue.Version != history.Version ||
				issue.Placement == nil || *issue.Placement != *history.Placement {
				t.Fatalf("replacement board rewrote original placement: before=%+v after=%+v", history, issue)
			}
			continue
		}
		notice = issue
	}
	if notice.Generation != row.Generation || notice.Task != link.Local || notice.Remote != "" ||
		notice.Placement != nil || notice.Inbox == "" {
		t.Fatalf("unexpected replacement-board notice: %+v", notice)
	}
	if err := b.Resolve(original.Project, notice.ID, notice.Version, "project-local"); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("notice authorized projection of the old task: %v", err)
	}
	if err := b.Resolve(original.Project, history.ID, history.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("old generation authorized projection of the old task: %v", err)
	}
	checkBackend(t, b.Resolve(original.Project, notice.ID, notice.Version, "acknowledge"))
	commitTaskDelta(t, b, original.Project)
	scan()
	replacement, _, err := b.taskByLocal(row, link.Local)
	checkBackend(t, err)
	old, _, err := b.taskByLocal(original, link.Local)
	checkBackend(t, err)
	state, err := b.local.Eligibility(nil).InspectTask(original.Project, link.Local)
	checkBackend(t, err)
	hold, err := b.db.Get(tracking.TodoistPlacementHoldNamespace, string(link.Local))
	checkBackend(t, err)
	operations, err := b.Operations(original.Project, "")
	checkBackend(t, err)
	if replacement.Local != "" || old.Remote != link.Remote || string(old.Latest) != string(wire) ||
		state.Reason != tracking.EligibilityTodoistPlacement || string(hold) != original.Generation || len(operations.Operations) != 0 {
		t.Fatalf("replacement-board scan altered the held task: replacement=%+v historical=%+v eligibility=%s hold=%q operations=%+v",
			replacement, old, state.Reason, hold, operations)
	}
}

func TestTodoistInitialChildUsesCurrentObservedNativePlacement(t *testing.T) {
	for _, test := range []struct {
		name    string
		section any
		want    tracking.EligibilityReason
	}{
		{"backlog", "backlog", tracking.EligibilityReady},
		{"unsectioned", nil, tracking.EligibilityReady},
		{"advanced", "ship", tracking.EligibilityTodoistPlacement},
	} {
		t.Run(test.name, func(t *testing.T) {
			b, row, _ := backendFixture(t)
			parent := changeFixtureTask(t, fixtureRemote("native-parent", row.RemoteProject, "", false), "section_id", "qa")
			commitTaskDelta(t, b, row.Project, parent)
			row, raw, err := b.readConnection(row.Project)
			checkBackend(t, err)
			checkBackend(t, b.export(t.Context(), nil, row, raw))
			issues, _, err := b.Issues(row.Project, "")
			checkBackend(t, err)
			if len(issues) != 1 || issues[0].Reason != conflictInitialPlacement {
				t.Fatalf("missing parent hold issue: %+v", issues)
			}
			parentIssue := issues[0]
			checkBackend(t, b.Resolve(row.Project, parentIssue.ID, parentIssue.Version, "project-local"))
			hold, err := b.db.Get(tracking.TodoistPlacementHoldNamespace, string(parentIssue.Task))
			checkBackend(t, err)
			if hold != nil {
				t.Fatal("explicit resolution did not clear parent hold")
			}

			updated := changeFixtureTask(t, parent, "section_id", test.section)
			child := changeFixtureTask(t, fixtureRemote("new-child", row.RemoteProject, "native-parent", false), "section_id", nil)
			commitTaskDelta(t, b, row.Project, child, updated)
			_, err = b.local.EnableProjectExecution(row.Project, 0, "fixture-operator")
			checkBackend(t, err)
			link, _, err := b.taskByRemote(row, "new-child")
			checkBackend(t, err)
			state, err := b.local.Eligibility(nil).InspectTask(row.Project, link.Local)
			checkBackend(t, err)
			graph, err := b.local.GetTaskRelationships(row.Project, link.Local)
			checkBackend(t, err)
			if state.Reason != test.want || graph.ParentID != parentIssue.Task || link.Position.Parent != "native-parent" ||
				link.Position.Section != "" || state.Task.Phase != tracking.PhaseBacklog ||
				state.Task.Plan != (tracking.PlanVersion{}) || state.Task.PR != (tracking.PRRevision{}) {
				t.Fatalf("child intake disagrees with current provider placement: got %s want %s, state=%+v graph=%+v binding=%+v",
					state.Reason, test.want, state.Task, graph, link)
			}
		})
	}
}
