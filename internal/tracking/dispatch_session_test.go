package tracking

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	fixtureDispatchToken = "11111111-1111-4111-8111-111111111111"
	fixtureConversation  = "22222222-2222-4222-8222-222222222222"
)

// dispatchClock advances one second on every reading, so each record and
// each end has its own time.
type dispatchClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *dispatchClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(time.Second)
	return c.at
}

func dispatchFixture(t *testing.T) (*Local, *store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tracking.db")
	db := openFixture(t, path)
	return NewLocal(db, (&dispatchClock{at: fixtureTime}).now), db, path
}

func dispatchDraft(owner project.ID, task TaskID, session string) DispatchSession {
	return DispatchSession{Session: session, ProjectID: owner, TaskID: task, Harness: "claude", Kind: DispatchKindDispatch,
		Phase: PhaseBacklog, Skill: "shipit-investigate", Conversation: fixtureConversation, DispatchToken: fixtureDispatchToken,
		Dir: "/work/project"}
}

func TestDispatchSessionRecordIsKeptWithoutChangingTheTask(t *testing.T) {
	local, db, path := dispatchFixture(t)
	owner := createProject(t, local, projectID(1)).ID
	other := createProject(t, local, projectID(2)).ID
	task := createTask(t, local, owner)
	neighbour := createTask(t, local, owner)
	before, err := local.ProjectChanges(owner, 0)
	require(t, err)

	draft := dispatchDraft(owner, task.ID, "shipit-00000000-claude-1")
	record, err := local.RecordDispatchSession(t.Context(), draft)
	require(t, err)
	want := draft
	want.StartedAt = record.StartedAt
	want.ID = fmt.Sprintf("%016x-%s", record.StartedAt.UnixNano(), draft.Session)
	assertEqual(t, record, want)
	if record.StartedAt.IsZero() || record.StartedAt.Location() != time.UTC || !record.Valid() {
		t.Fatalf("record %+v", record)
	}
	resumed, err := local.RecordDispatchSession(t.Context(), DispatchSession{Session: "shipit-00000000-codex-1", ProjectID: owner,
		TaskID: task.ID, Harness: "codex", Kind: DispatchKindResume, Phase: PhaseBacklog, Conversation: fixtureConversation, Dir: "/work/project"})
	require(t, err)

	// Each task lists its own records, whichever sorts first in the store.
	idle := createTask(t, local, owner)
	beside, err := local.RecordDispatchSession(t.Context(), dispatchDraft(owner, neighbour.ID, "shipit-00000000-claude-9"))
	require(t, err)
	listed, err := local.DispatchSessions(owner, task.ID)
	require(t, err)
	assertEqual(t, listed, DispatchSessionList{Sessions: []DispatchSession{resumed, record}})
	listed, err = local.DispatchSessions(owner, neighbour.ID)
	require(t, err)
	assertEqual(t, listed, DispatchSessionList{Sessions: []DispatchSession{beside}})
	none, err := local.DispatchSessions(owner, idle.ID)
	require(t, err)
	assertEqual(t, none, DispatchSessionList{})
	open, err := local.OpenDispatchSessions()
	require(t, err)
	assertEqual(t, open, []DispatchSession{record, beside, resumed})

	// The record is not part of the task and wakes only its project.
	stored, err := local.GetTask(owner, task.ID)
	require(t, err)
	assertEqual(t, stored, task)
	mark, err := local.ProjectChanges(owner, before.Watermark)
	require(t, err)
	foreign, err := local.ProjectChanges(other, before.Watermark)
	require(t, err)
	if !mark.Changed || foreign.Changed {
		t.Fatalf("changes: own %+v, another project %+v", mark, foreign)
	}
	status, err := local.GetNativeStatus(owner, task.ID)
	require(t, err)
	if status.Last != nil || len(status.Candidates) != 0 || len(status.History) != 0 {
		t.Fatalf("a dispatch record became a native session: %+v", status)
	}

	// The end is recorded once, with how the daemon observed it.
	ended, err := local.EndDispatchSession(t.Context(), draft.Session, DispatchEndOverview)
	require(t, err)
	want.End, want.EndedAt = DispatchEndOverview, ended.EndedAt
	assertEqual(t, ended, want)
	if !ended.EndedAt.After(ended.StartedAt) || !ended.Valid() {
		t.Fatalf("ended record %+v", ended)
	}
	_, err = local.EndDispatchSession(t.Context(), draft.Session, DispatchEndExited)
	assertError(t, err, ErrNotFound)
	open, err = local.OpenDispatchSessions()
	require(t, err)
	assertEqual(t, open, []DispatchSession{beside, resumed})

	// Records survive the store being closed and opened again.
	require(t, db.Close())
	db, err = store.Open(path)
	require(t, err)
	defer func() { require(t, db.Close()) }()
	listed, err = NewLocal(db, nil).DispatchSessions(owner, task.ID)
	require(t, err)
	assertEqual(t, listed, DispatchSessionList{Sessions: []DispatchSession{resumed, ended}})
}

func TestDispatchSessionNameReuseClosesTheStaleRecord(t *testing.T) {
	local, _, _ := dispatchFixture(t)
	owner := createProject(t, local, projectID(1)).ID
	task := createTask(t, local, owner)
	draft := dispatchDraft(owner, task.ID, "shipit-00000000-claude-1")
	first, err := local.RecordDispatchSession(t.Context(), draft)
	require(t, err)
	// tmux gives the name again only after the first session ended, which
	// no daemon observed.
	second, err := local.RecordDispatchSession(t.Context(), draft)
	require(t, err)
	listed, err := local.DispatchSessions(owner, task.ID)
	require(t, err)
	first.End, first.EndedAt = DispatchEndUnobserved, second.StartedAt
	assertEqual(t, listed.Sessions, []DispatchSession{second, first})
	open, err := local.OpenDispatchSessions()
	require(t, err)
	assertEqual(t, open, []DispatchSession{second})

	// One instant cannot hold two records of one session name.
	frozen := NewLocal(local.db, func() time.Time { return second.StartedAt })
	_, err = frozen.RecordDispatchSession(t.Context(), draft)
	assertError(t, err, ErrConflict)
}

func TestDispatchSessionRefusesWhatItCannotRecord(t *testing.T) {
	local, _, _ := dispatchFixture(t)
	owner := createProject(t, local, projectID(1)).ID
	task := createTask(t, local, owner)
	valid := dispatchDraft(owner, task.ID, "shipit-00000000-claude-1")
	for name, change := range map[string]func(*DispatchSession){
		"preset id":                func(s *DispatchSession) { s.ID = "0-shipit-00000000-claude-1" },
		"preset start":             func(s *DispatchSession) { s.StartedAt = fixtureTime },
		"preset end":               func(s *DispatchSession) { s.End = DispatchEndExited },
		"preset end time":          func(s *DispatchSession) { s.EndedAt = fixtureTime },
		"foreign session name":     func(s *DispatchSession) { s.Session = "persons-session" },
		"session name with format": func(s *DispatchSession) { s.Session = "shipit-#{pane_pid}" },
		"empty session name":       func(s *DispatchSession) { s.Session = "shipit-" },
		"project":                  func(s *DispatchSession) { s.ProjectID = "p" },
		"task":                     func(s *DispatchSession) { s.TaskID = "t" },
		"harness":                  func(s *DispatchSession) { s.Harness = "sh" },
		"kind":                     func(s *DispatchSession) { s.Kind = "run" },
		"phase":                    func(s *DispatchSession) { s.Phase = "Not A Phase" },
		"relative directory":       func(s *DispatchSession) { s.Dir = "work" },
		"directory with a control": func(s *DispatchSession) { s.Dir = "/work\n/project" },
		"long directory":           func(s *DispatchSession) { s.Dir = "/" + strings.Repeat("d", 4096) },
		"skill":                    func(s *DispatchSession) { s.Skill = "-rf" },
		"conversation":             func(s *DispatchSession) { s.Conversation = "latest" },
		"missing token":            func(s *DispatchSession) { s.DispatchToken = "" },
		"server process":           func(s *DispatchSession) { s.ServerPID = -1 },
		"token":                    func(s *DispatchSession) { s.DispatchToken = "token" },
		"resume without conversation": func(s *DispatchSession) {
			s.Kind, s.Skill, s.DispatchToken, s.Conversation = DispatchKindResume, "", "", ""
		},
		"resume with a skill": func(s *DispatchSession) { s.Kind, s.DispatchToken = DispatchKindResume, "" },
		"resume with a token": func(s *DispatchSession) { s.Kind, s.Skill = DispatchKindResume, "" },
	} {
		draft := valid
		change(&draft)
		if _, err := local.RecordDispatchSession(t.Context(), draft); err != ErrInvalid {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A custom prompt has no skill, and Codex names no conversation up front.
	// The record keeps the tmux server process the session was started on.
	custom := valid
	custom.Skill, custom.Conversation, custom.Harness, custom.ServerPID = "", "", "codex", 4242
	recorded, err := local.RecordDispatchSession(t.Context(), custom)
	if err != nil {
		t.Fatalf("custom dispatch: %v", err)
	}
	if open, err := local.OpenDispatchSessions(); err != nil || len(open) != 1 || open[0] != recorded || open[0].ServerPID != 4242 {
		t.Fatalf("the record of the server process: %+v, %v", open, err)
	}
	missing := valid
	missing.TaskID = taskID(99)
	_, err = local.RecordDispatchSession(t.Context(), missing)
	assertError(t, err, ErrNotFound)
	_, err = local.DispatchSessions(owner, taskID(99))
	assertError(t, err, ErrNotFound)
	_, err = local.DispatchSessions(owner, "t")
	assertError(t, err, ErrInvalid)
	for _, tc := range [][2]string{{"persons-session", DispatchEndOverview}, {valid.Session, "killed"}, {valid.Session, ""}} {
		if _, err := local.EndDispatchSession(t.Context(), tc[0], tc[1]); err != ErrInvalid {
			t.Errorf("end %q as %q: %v", tc[0], tc[1], err)
		}
	}
	_, err = local.EndDispatchSession(t.Context(), "shipit-00000000-claude-9", DispatchEndExited)
	assertError(t, err, ErrNotFound)
	open, err := local.OpenDispatchSessions()
	require(t, err)
	if len(open) != 1 || open[0].Harness != "codex" {
		t.Fatalf("refused records were kept: %+v", open)
	}
}

func TestDispatchSessionListIsBoundedAndNewestFirst(t *testing.T) {
	local, _, _ := dispatchFixture(t)
	owner := createProject(t, local, projectID(1)).ID
	task := createTask(t, local, owner)
	total := MaxDispatchSessions + 1
	var names []string
	for i := range total {
		name := fmt.Sprintf("shipit-00000000-claude-%d", i+1)
		_, err := local.RecordDispatchSession(t.Context(), dispatchDraft(owner, task.ID, name))
		require(t, err)
		names = append(names, name)
	}
	listed, err := local.DispatchSessions(owner, task.ID)
	require(t, err)
	if !listed.More || len(listed.Sessions) != MaxDispatchSessions {
		t.Fatalf("listed %d records, more %v", len(listed.Sessions), listed.More)
	}
	for i, record := range listed.Sessions {
		if want := names[total-1-i]; record.Session != want {
			t.Fatalf("record %d is %s, want %s", i, record.Session, want)
		}
	}
	open, err := local.OpenDispatchSessions()
	require(t, err)
	if len(open) != total {
		t.Fatalf("open records: %d", len(open))
	}
}

func TestDispatchSessionCorruptRecordsAreReported(t *testing.T) {
	plant := func(t *testing.T, db *store.Store, namespace, key, value string) {
		t.Helper()
		require(t, db.Write([]store.Change{{Namespace: namespace, Key: key, Value: []byte(value)}},
			[]store.NewEvent{{Namespace: "fixture", Data: []byte(`{}`)}}))
	}
	setup := func(t *testing.T) (*Local, *store.Store, DispatchSession) {
		t.Helper()
		local, db, _ := dispatchFixture(t)
		owner := createProject(t, local, projectID(1)).ID
		task := createTask(t, local, owner)
		record, err := local.RecordDispatchSession(t.Context(), dispatchDraft(owner, task.ID, "shipit-00000000-claude-1"))
		require(t, err)
		return local, db, record
	}
	records := func(record DispatchSession) string { return "tracking.dispatch_sessions." + string(record.ProjectID) }
	key := func(record DispatchSession) string { return string(record.TaskID) + "/" + record.ID }
	const index = "tracking.dispatch_sessions_open"
	failAll := func(t *testing.T, local *Local, record DispatchSession, list bool) {
		t.Helper()
		_, err := local.OpenDispatchSessions()
		assertError(t, err, store.ErrCorrupt)
		_, err = local.EndDispatchSession(t.Context(), record.Session, DispatchEndExited)
		assertError(t, err, store.ErrCorrupt)
		_, err = local.RecordDispatchSession(t.Context(), dispatchDraft(record.ProjectID, record.TaskID, record.Session))
		assertError(t, err, store.ErrCorrupt)
		if list {
			_, err = local.DispatchSessions(record.ProjectID, record.TaskID)
			assertError(t, err, store.ErrCorrupt)
		}
	}
	t.Run("record that is not one", func(t *testing.T) {
		local, db, record := setup(t)
		plant(t, db, records(record), key(record), `{"id":"x"}`)
		failAll(t, local, record, true)
	})
	t.Run("record that is not JSON", func(t *testing.T) {
		local, db, record := setup(t)
		plant(t, db, records(record), key(record), `{`)
		failAll(t, local, record, true)
	})
	t.Run("record under another key", func(t *testing.T) {
		local, db, record := setup(t)
		other := record
		other.Session = "shipit-00000000-claude-2"
		other.ID = strings.Replace(record.ID, record.Session, other.Session, 1)
		raw, err := db.Get(records(record), key(record))
		require(t, err)
		plant(t, db, records(record), key(record), strings.ReplaceAll(string(raw), record.Session, other.Session))
		failAll(t, local, record, true)
	})
	t.Run("open index that is not JSON", func(t *testing.T) {
		local, db, record := setup(t)
		plant(t, db, index, record.Session, `{`)
		failAll(t, local, record, false)
	})
	t.Run("open index without a record", func(t *testing.T) {
		local, db, record := setup(t)
		plant(t, db, index, record.Session, `{"project_id":"`+string(record.ProjectID)+`","key":"`+string(record.TaskID)+`/gone"}`)
		failAll(t, local, record, false)
	})
	t.Run("open index of an invalid project", func(t *testing.T) {
		local, db, record := setup(t)
		plant(t, db, index, record.Session, `{"project_id":"p","key":"k"}`)
		failAll(t, local, record, false)
	})
	t.Run("open index of an ended record", func(t *testing.T) {
		local, db, record := setup(t)
		raw, err := db.Get(index, record.Session)
		require(t, err)
		_, err = local.EndDispatchSession(t.Context(), record.Session, DispatchEndExited)
		require(t, err)
		plant(t, db, index, record.Session, string(raw))
		failAll(t, local, record, false)
	})
	t.Run("open index of another session's record", func(t *testing.T) {
		local, db, record := setup(t)
		raw, err := db.Get(index, record.Session)
		require(t, err)
		plant(t, db, index, "shipit-00000000-claude-2", string(raw))
		_, err = local.OpenDispatchSessions()
		assertError(t, err, store.ErrCorrupt)
		_, err = local.EndDispatchSession(t.Context(), "shipit-00000000-claude-2", DispatchEndExited)
		assertError(t, err, store.ErrCorrupt)
	})
}
