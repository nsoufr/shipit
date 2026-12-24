package overview

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	claudeTalk = "11111111-1111-4111-8111-111111111111"
	codexTalk  = "22222222-2222-4222-8222-222222222222"
)

// talking opens the task with a finder that returns items, or err, and a
// session host holding sessions.
func talking(t *testing.T, f *interactionFixture, items []conversations.Conversation, err error, sessions ...sessionhost.Session) (*Model, *[]tracking.TaskID) {
	t.Helper()
	m, _ := withSessions(t, f, sessions...)
	var asked []tracking.TaskID
	m.SetConversations(func(_ context.Context, scope project.ID, task tracking.TaskID) ([]conversations.Conversation, error) {
		if scope != owner {
			t.Fatalf("wrong project %s", scope)
		}
		asked = append(asked, task)
		return items, err
	})
	drain(m, m.loadDetail())
	return m, &asked
}

func taskTalks() []conversations.Conversation {
	return []conversations.Conversation{
		{Harness: "claude", ID: claudeTalk, Dir: "/work/repo", Updated: fakeNow.Add(-12 * time.Minute), Summary: "/shipit-shape Shipit task task-1 \x1b[31mred"},
		{Harness: "codex", ID: codexTalk, Dir: "/work/linked", Updated: fakeNow.Add(-49 * time.Hour)},
	}
}

func TestConversationsTabListsTheTaskConversationsNewestFirst(t *testing.T) {
	f := newInteractionFixture(t)
	live := running(f.value.ID, Claude, "shipit-task-1-claude-1", 12*time.Minute)
	live.Labels.Conversation = claudeTalk
	m, asked := talking(t, f, taskTalks(), nil, live)
	m.SetLaunchNote(func(h Harness) string {
		if h == Codex {
			return "Codex keeps its agents key."
		}
		return ""
	})
	if len(*asked) != 1 || (*asked)[0] != f.value.ID {
		t.Fatalf("asked for %v", *asked)
	}
	// The dispatch panel counts them; v shows them.
	contains(t, visible(m), "[v]  2 conversations, 0 daemon runs")
	drain(m, key(m, 'v', 0))
	screen := visible(m)
	contains(t, screen, " Conversations ")
	contains(t, screen, "Conversations · 2")
	contains(t, screen, "› ● Claude · 12m ago · live")
	contains(t, screen, "“/shipit-shape Shipit task task-1  [31mred”")
	contains(t, screen, "/work/repo · "+claudeTalk)
	contains(t, screen, "  Codex · 2d ago")
	contains(t, screen, "Daemon-recorded native runs")
	contains(t, screen, "No verified continuation with a ready workspace")
	contains(t, screen, "⏎ / r attach")
	assertOnlyStyles(t, m.View().Content)
	// Enter on a live conversation returns to its session at once.
	quits(t, key(m, tea.KeyEnter, 0))
	if m.Reattach() != live {
		t.Fatalf("reattach %+v", m.Reattach())
	}
	m.ReturnFromNative(nil, "")
	drain(m, m.resume)
	fixedClock(m)
	// Another is reviewed, then resumed in a new session.
	key(m, tea.KeyDown, 0)
	if cmd := key(m, 'r', 0); cmd != nil {
		t.Fatal("r resumed without a review")
	}
	screen = visible(m)
	contains(t, screen, "Resume Codex conversation")
	// The resume review says how Codex starts.
	contains(t, screen, "Codex keeps its agents key.")
	contains(t, m.detail().confirmation.items[0].subject, "Conversation "+codexTalk+" · task task-1 · updated 2026-12-07T08:00:00Z")
	contains(t, screen, "Resumes Codex in /work/linked in a background session.")
	contains(t, screen, "⏎ resume   esc cancel")
	if key(m, 'x', 0) != nil || m.Reopen().TaskID != "" {
		t.Fatal("an unrelated key resumed")
	}
	quits(t, key(m, tea.KeyEnter, 0))
	want := Reopen{ProjectID: owner, TaskID: f.value.ID, Conversation: taskTalks()[1], Phase: f.value.Phase}
	if m.Reopen() != want {
		t.Fatalf("reopen %+v", m.Reopen())
	}
	m.ReturnFromNative(nil, "")
	if m.Reopen().TaskID != "" || m.detail().output != "Codex session ended" {
		t.Fatalf("after the session ended: %+v %q", m.Reopen(), m.detail().output)
	}
}

func TestConversationsTabKeepsTheNativeRunsVerifiedPath(t *testing.T) {
	f := newInteractionFixture(t)
	f.status = tracking.NativeStatus{TaskID: f.value.ID, Candidates: []tracking.RunID{"run-1"}}
	m, _ := talking(t, f, taskTalks()[1:], nil)
	drain(m, m.showTab(m.detail(), talks))
	contains(t, visible(m), "Native · run run-1")
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "Open native session")
	_ = key(m, 'y', 0)
	if got := m.Handoff(); got.RunID != "run-1" || got.TaskID != f.value.ID {
		t.Fatalf("native handoff %+v", got)
	}
	// Held native ownership offers nothing.
	m, _ = talking(t, f, taskTalks()[1:], nil)
	f.status.Last = &tracking.NativeSession{AttemptID: "attempt", State: tracking.NativeLaunchIntended}
	drain(m, m.showTab(m.detail(), talks))
	contains(t, visible(m), "Native ownership is held")
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	if c := m.detail().confirmation; c == nil || c.chosen || len(c.items) != 0 {
		t.Fatalf("held ownership offered %+v", c)
	}
}

func TestConversationsTabStates(t *testing.T) {
	f := newInteractionFixture(t)
	m := openFixture(t, f, detailLocation{owner: owner, task: f.value.ID, panel: talks})
	contains(t, visible(m), "Conversation discovery is unavailable here.")
	m, _ = talking(t, f, nil, errors.New("unreadable"))
	drain(m, m.showTab(m.detail(), talks))
	contains(t, visible(m), "Conversations could not be read. Press r to reload.")
	if strings.Contains(visible(m), "[v]") {
		t.Fatal("a failed read counted conversations")
	}
	m, _ = talking(t, f, nil, nil)
	drain(m, m.showTab(m.detail(), talks))
	contains(t, visible(m), "No Claude or Codex conversation names this task.")
	m.detail().talks = nil
	contains(t, visible(m), "Looking for conversations…")
	// A list for another task changes nothing; one conversation is singular.
	m.Update(conversationsListed{owner: owner, task: "task-2", items: taskTalks()})
	if m.detail().talks != nil {
		t.Fatal("another task's conversations were shown")
	}
	drain(m, m.showTab(m.detail(), summary))
	m.Update(conversationsListed{owner: owner, task: f.value.ID, items: taskTalks()[:1]})
	contains(t, visible(m), "[v]  1 conversation, 0 daemon runs")
	_, _ = m.Update(tea.WindowSizeMsg{Width: 140, Height: 12})
	contains(t, visible(m), "[v]  1 conversation")
	// v on Artifacts still browses versions; on the inbox it does nothing.
	if m.listConversations(&detailState{detailLocation: detailLocation{owner: owner, panel: inbox}}) != nil {
		t.Fatal("the inbox looked for conversations")
	}
	// Without background sessions, a resume runs in the foreground.
	request := Reopen{Conversation: conversations.Conversation{Harness: "claude", Dir: "/w"}}
	contains(t, strings.Join(reopenLines(&confirmation{}, request), "\n"), "Resumes Claude in /w and returns on exit.")
	contains(t, strings.Join(reopenLines(&confirmation{}, request), "\n"), "records nothing and starts no background run.")
	// In a background session the daemon records it.
	contains(t, strings.Join(reopenLines(&confirmation{background: true}, request), "\n"),
		"Shipit checks the directory is still a worktree of this project. The daemon records the session and starts no daemon run.")
}

func TestConversationsHelp(t *testing.T) {
	f := newInteractionFixture(t)
	m, _ := talking(t, f, taskTalks()[1:], nil)
	drain(m, m.showTab(m.detail(), talks))
	key(m, '?', 0)
	contains(t, visible(m), "Keys · Conversations")
	contains(t, visible(m), "Attach to the selected conversation while it runs, else review resuming it")
	key(m, '?', 0)
	key(m, tea.KeyEnter, 0)
	key(m, '?', 0)
	contains(t, visible(m), "Keys · Resume")
	key(m, '?', 0)
	key(m, tea.KeyEscape, 0)
	// v from the Artifacts tab opens the selected artifact's versions, not
	// the conversations.
	drain(m, m.showTab(m.detail(), artifacts))
	drain(m, key(m, 'v', 0))
	if m.detail().panel != versions {
		t.Fatalf("v on artifacts opened %v", m.detail().panel)
	}
}

func TestTask60ExpiredConversationReadReportsPartial(t *testing.T) {
	f := newInteractionFixture(t)
	m, _ := talking(t, f, nil, nil)
	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	m.ctx = ctx
	m.SetConversations(func(ctx context.Context, _ project.ID, _ tracking.TaskID) ([]conversations.Conversation, error) {
		if ctx.Err() != context.DeadlineExceeded {
			t.Fatal("fixture did not supply an expired read context")
		}
		return nil, errors.New("finder stopped")
	})
	drain(m, m.listConversations(m.detail()))
	contains(t, visible(m), "0+ conversations")
}

func TestTask60TokenMatchesRunningClaudeWithoutConversationLabel(t *testing.T) {
	f := newInteractionFixture(t)
	items := taskTalks()
	items[0].DispatchToken, items[0].Title, items[0].Phase = "fresh-token", "Token-matched title", string(f.value.Phase)
	items[1].Updated, items[1].Dir = items[0].Updated, items[0].Dir
	live := running(f.value.ID, Claude, "new-claude", time.Minute)
	live.Labels.DispatchToken, live.Labels.Phase = "fresh-token", string(f.value.Phase)
	m, _ := talking(t, f, items, nil, live)
	view := visible(m)
	contains(t, view, "1 session, 0 runs")
	contains(t, view, "Token-matched title")
	if strings.Contains(view, "○ Claude") || strings.Count(view, "Token-matched title") != 1 {
		t.Fatalf("live title was duplicated in the sidebar: %s", view)
	}
	drain(m, m.showTab(m.detail(), talks))
	contains(t, visible(m), "● Claude")
	quits(t, key(m, tea.KeyEnter, 0))
	equal(t, m.Reattach().ID, live.ID)
}

func TestConversationsAttachDaemonSessionBeforeTranscript(t *testing.T) {
	f := newInteractionFixture(t)
	live := running(f.value.ID, Codex, "shipit-daemon", time.Minute)
	live.Labels.Run = "run-live"
	f.status = tracking.NativeStatus{
		TaskID:     f.value.ID,
		Candidates: []tracking.RunID{"run-ready"},
		History:    []tracking.RunID{"run-live", "run-ended"},
		CandidateDetails: map[tracking.RunID]tracking.NativeCandidateDetails{
			"run-live":  {Adapter: "codex", State: tracking.DaemonRunRunning},
			"run-ended": {Adapter: "codex"},
		},
	}
	m, _ := talking(t, f, taskTalks()[1:], nil, live)
	for _, shortcut := range []rune{'r', '1'} {
		quits(t, key(m, shortcut, 0))
		if m.Reattach() != live {
			t.Fatalf("reattach with %q: %+v", shortcut, m.Reattach())
		}
		m.ReturnDetached(live)
		drain(m, m.resume)
	}
	contains(t, visible(m), "Agents · 1 running")
	mark := m.boardSession(f.value.ID)
	if mark != "● Codex" {
		t.Fatalf("card mark = %q", mark)
	}
	drain(m, m.showTab(m.detail(), talks))
	m.Update(sessionsListed{items: []sessionhost.Session{live}})
	m.Update(sessionsListed{items: []sessionhost.Session{live}})
	screen := visible(m)
	contains(t, screen, "Codex · live · run run-live")
	contains(t, screen, "run run-ended")
	if strings.Count(screen, "run run-live") != 1 {
		t.Fatalf("live run is duplicated:\n%s", screen)
	}
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	if items := m.detail().confirmation.items; len(items) != 1 || items[0].session.RunID != "run-ready" {
		t.Fatalf("native review: %+v", items)
	}
	key(m, tea.KeyEsc, 0)
	key(m, tea.KeyUp, 0)
	quits(t, key(m, tea.KeyEnter, 0))
	if m.Reattach() != live {
		t.Fatalf("reattach %+v", m.Reattach())
	}
	m.Update(sessionsListed{})
	if m.detail().selectedID() != "" {
		t.Fatal("an ended session selection moved to another row")
	}
}

func TestConversationsReturnAfterDetachingFromDaemonSession(t *testing.T) {
	f := newInteractionFixture(t)
	live := running(f.value.ID, Codex, "shipit-daemon", time.Minute)
	live.Labels.Run = "run_live"
	m, _ := talking(t, f, nil, nil, live)
	drain(m, m.showTab(m.detail(), talks))
	quits(t, key(m, tea.KeyEnter, 0))
	m.ReturnDetached(live)
	if m.detail().output != "Codex is still running · ⏎ to return to this session" {
		t.Fatalf("detach result: %q", m.detail().output)
	}
	quits(t, key(m, tea.KeyEnter, 0))
	if m.Reattach() != live {
		t.Fatalf("reattach %+v", m.Reattach())
	}
}

func TestConversationRefreshKeepsManualPositionAndManagedIdentity(t *testing.T) {
	f := newInteractionFixture(t)
	live := running(f.value.ID, Codex, "shipit-daemon", time.Minute)
	live.Labels.Run = "run-live"
	m, _ := talking(t, f, taskTalks()[:1], nil, live)
	drain(m, m.showTab(m.detail(), talks))

	newest := taskTalks()[1]
	newest.Updated = fakeNow
	msg := conversationsListed{owner: owner, task: f.value.ID, items: []conversations.Conversation{newest, taskTalks()[0]}}
	m.Update(msg)
	key(m, 'r', 0)
	if got := m.detail().confirmation.items[0].reopen.Conversation.ID; got != codexTalk {
		t.Fatalf("latest conversation shortcut selected %q, want %q", got, codexTalk)
	}

	key(m, tea.KeyEsc, 0)
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	msg.items = msg.items[:1]
	m.Update(msg)
	quits(t, key(m, 'r', 0))
	if m.Reattach() != live {
		t.Fatalf("attach after transcript refresh: %+v", m.Reattach())
	}
}
