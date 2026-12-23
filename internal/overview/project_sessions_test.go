package overview

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestProjectSessionsDispatch(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.hasData = true
	m.card, m.cardPhase = f.value.ID, f.value.Phase
	m.saved.flow = tracking.FlowView{ProjectID: owner, Source: "repository", Definition: flow.Definition{
		Phases: []flow.Phase{
			{Name: "z-first", Skills: map[string]string{"shared": "shared", "alpha": "alpha", "zeta": "zeta"},
				Autopilot: &flow.Autopilot{Skill: "zeta", Harness: "codex"}},
			{Name: "a-last", Skills: map[string]string{"shared": "shared"}},
		},
	}}
	m.SetDispatchCheck(func(_ project.ID, h Harness) (string, string) {
		if h == Claude {
			return "/repo", "Claude is not on PATH"
		}
		return "/repo", ""
	})
	m.SetLaunchProfile(func(_ project.ID, h Harness, p tracking.Phase) string {
		return string(h) + " profile " + string(p)
	})
	m.SetProjectSkill(func(_ tracking.FlowView, p tracking.Phase, h Harness, name string) (skills.Document, bool, error) {
		if p == "a-last" {
			return skills.Document{}, false, errors.New("Accept the current repository flow")
		}
		if h != Codex {
			t.Fatalf("skill used %s, want Codex", h)
		}
		doc, err := (skills.Source{}).Skill("shipit-shape", "shipit-shape/SKILL.md")
		return doc, name == "zeta", err
	})

	drain(m, m.boardKey("S"))
	contains(t, visible(m), "Sessions")
	contains(t, visible(m), "Claude is not on PATH")
	m.detailKey("c")
	if m.detail().confirmation != nil {
		t.Fatal("missing Claude opened a prompt")
	}
	m.detailKey("s")
	for i, want := range []string{"z-first / zeta", "z-first / alpha", "z-first / shared", "a-last / shared"} {
		equal(t, m.detail().confirmation.items[i].label, want)
	}
	m.detailKey("enter")
	contains(t, visible(m), "codex profile z-first")
	quits(t, m.detailKey("enter"))
	request := m.Dispatch()
	equal(t, request.TaskID, "")
	equal(t, request.Phase, "z-first")
	equal(t, request.Harness, Codex)
	equal(t, request.Prompt, "$zeta Shipit session in project "+string(owner)+". This session has no card.")
	m.ReturnFromNative(nil, "")
	m.detailKey("s")
	m.detailKey("enter")
	m.detailKey("h")
	if m.detail().confirmation != nil {
		t.Fatal("switching skill harness to the missing Claude left a review")
	}
	m.detailKey("h")
	m.detailKey("c")
	m.detail().inputText("- Read repository conventions.")
	m.detailKey("enter")
	m.SetProjectDispatchCheck(func(_ project.ID, _ Harness) (string, string) {
		return "/new-project-directory", ""
	})
	m.detailKey("h")
	m.detailKey("h")
	quits(t, m.detailKey("enter"))
	request = m.Dispatch()
	equal(t, request.TaskID, "")
	equal(t, request.Phase, "")
	equal(t, request.Harness, Codex)
	equal(t, request.Dir, "/new-project-directory")
	equal(t, request.Prompt, "Shipit session in project "+string(owner)+". This session has no card.\n\n- Read repository conventions.")
}

func TestProjectSessionsNoSkillsAndIsolation(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.hasData = true
	m.card, m.cardPhase = f.value.ID, f.value.Phase
	cardless := running("", Codex, "shipit-session-codex-1", time.Minute)
	card := running(f.value.ID, Claude, "shipit-card-claude-1", 0)
	other := running("", Claude, "shipit-session-claude-2", 0)
	other.Labels.Project = "another-project"
	host := &fakeSessions{items: []sessionhost.Session{card, cardless, other}}
	m.SetSessions(host, "")
	m.Update(m.listSessions()())
	equal(t, m.boardSession(f.value.ID), "● Claude")
	if got := visible(m); strings.Count(got, "sessions ●1") != 1 {
		t.Fatalf("board session hint did not report one cardless session: %s", got)
	}
	drain(m, m.boardKey("shift+s"))
	contains(t, visible(m), "No phase skills")
	m.height = 15
	contains(t, visible(m), "No phase skills")
	contains(t, visible(m), "[c] Custom prompt")
	m.height = 24
	heading, help := m.helpKeys()
	equal(t, heading, "Sessions")
	if strings.Contains(strings.Join(help, " "), "Choose a phase skill") {
		t.Fatal("empty project offered skill help")
	}
	contains(t, visible(m), "Return to Codex")
	if strings.Contains(visible(m), "Choose a phase skill") || strings.Contains(visible(m), "Return to Claude") {
		t.Fatalf("project panel included card or foreign session, or offered an empty picker: %s", visible(m))
	}
	m.detailKey("s")
	if m.detail().confirmation != nil {
		t.Fatal("opened empty skill picker")
	}
	quits(t, m.detailKey("r"))
	equal(t, m.Reattach().ID, cardless.ID)
	m.ReturnDetached(cardless)
	quits(t, m.detailKey("enter"))
	m.ReturnDetached(cardless)
	drain(m, m.resume)
	m.detailKey("x")
	contains(t, visible(m), "project "+string(owner)[:8])
	drain(m, m.detailKey("y"))
	equal(t, strings.Join(host.killed, ","), cardless.ID)
}

func TestProjectSessionsBoardKeyHintsFitAtEightyColumns(t *testing.T) {
	m, _ := overviewMoves(t, brokenCard(tracking.PhaseBuild))
	m.width, m.height = 80, 24
	if _, ok := m.movable(); !ok {
		t.Fatal("fixture has no movable selected card")
	}
	for _, count := range []int{1, 2, 99} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			host := &fakeSessions{}
			for i := range count {
				host.items = append(host.items, running("", Claude, fmt.Sprintf("shipit-session-claude-%d", i+1), 0))
			}
			m.SetSessions(host, "")
			m.Update(m.listSessions()())
			lines := detailScreen(m)
			footer := lines[len(lines)-1]
			want := fmt.Sprintf("S sessions ●%d", count)
			if !strings.Contains(footer, want) || !strings.Contains(footer, "? all keys") ||
				!strings.Contains(footer, "g move") || !strings.HasSuffix(footer, "q quit") || ansi.StringWidth(footer) >= 80 {
				t.Fatalf("80-column Keys row (%d cells): %q, want %q plus help and quit", ansi.StringWidth(footer), footer, want)
			}
		})
	}
}

func TestProjectCustomHarnessResetsWhenChangingProject(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.hasData = true
	drain(m, m.boardKey("S"))
	m.detailKey("h")
	contains(t, visible(m), "Dispatch → Codex")
	m.detailKey("esc")
	m.open(location{owner: another})
	drain(m, m.boardKey("S"))
	contains(t, visible(m), "Dispatch → Claude")
	m.detailKey("c")
	c := m.detail().confirmation
	equal(t, c.items[0].dispatch.ProjectID, another)
	equal(t, c.items[0].dispatch.Harness, Claude)
}

func TestProjectSkillIgnoresCardHarnessAndPreservesCustomDefault(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.hasData = true
	m.card, m.cardPhase = f.value.ID, f.value.Phase
	m.saved.flow = tracking.FlowView{ProjectID: owner, Definition: flow.Definition{
		Phases: []flow.Phase{{Name: string(f.value.Phase), Skills: map[string]string{"review": "review"},
			Autopilot: &flow.Autopilot{Skill: "review", Harness: "codex"}}},
	}}
	m.SetProjectDispatchCheck(func(project.ID, Harness) (string, string) { return "/repo", "" })
	m.SetLaunchProfile(func(p project.ID, h Harness, phase tracking.Phase) string {
		if p == owner && h == Codex && phase == "" {
			return "resolved project Codex profile"
		}
		if p == owner && h == Codex && phase == f.value.Phase {
			return "resolved phase Codex profile"
		}
		return ""
	})
	m.SetProjectSkill(func(tracking.FlowView, tracking.Phase, Harness, string) (skills.Document, bool, error) {
		doc, err := (skills.Source{}).Skill("shipit-shape", "shipit-shape/SKILL.md")
		return doc, true, err
	})
	host := &fakeSessions{items: []sessionhost.Session{running(f.value.ID, Claude, "shipit-card-claude-1", 0)}}
	m.SetSessions(host, "")
	m.Update(m.listSessions()())
	m.boardKey("h")
	equal(t, m.harnessFor(m.saved.flow, f.value.Phase), Claude)
	equal(t, m.boardSession(f.value.ID), "● Claude")

	drain(m, m.boardKey("S"))
	m.detailKey("h")
	contains(t, visible(m), "resolved project Codex profile")
	m.detailKey("s")
	m.detailKey("enter")
	c := m.detail().confirmation
	equal(t, c.items[c.index].dispatch.Harness, Codex)
	contains(t, visible(m), "resolved phase Codex profile")
	m.detailKey("h")
	c = m.detail().confirmation
	equal(t, c.items[c.index].dispatch.Harness, Claude)
	m.detailKey("esc")
	m.detailKey("c")
	c = m.detail().confirmation
	equal(t, c.items[0].dispatch.Harness, Codex)
}

func TestProjectSessionsSkillUnavailable(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.hasData = true
	m.saved.flow = tracking.FlowView{ProjectID: owner, Definition: flow.Definition{Phases: []flow.Phase{
		{Name: "inspect", Skills: map[string]string{"review_code": "review_code"}},
	}}}
	m.SetProjectSkill(func(tracking.FlowView, tracking.Phase, Harness, string) (skills.Document, bool, error) {
		return skills.Document{}, false, errors.New("Accept the current repository flow")
	})
	drain(m, m.boardKey("S"))
	m.detailKey("s")
	key(m, tea.KeyEnter, 0)
	contains(t, visible(m), "Accept the current repository flow")
	m.SetDispatchCheck(func(project.ID, Harness) (string, string) { return "", "No registered repository" })
	m.detailKey("c")
	contains(t, visible(m), "No registered repository")
	m.detailKey("s")
	key(m, tea.KeyEnter, 0)
	if m.detail().confirmation != nil || m.Dispatch().ProjectID != "" {
		t.Fatal("opened a review with no repository")
	}
}

func TestProjectPromptInstalledInlineAndCustomInBothHarnesses(t *testing.T) {
	brief := "Shipit session in project " + string(owner) + ". This session has no card."
	doc, err := (skills.Source{}).Skill("shipit-shape", "shipit-shape/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		harness Harness
		marker  string
	}{
		{Claude, "/"},
		{Codex, "$"},
	} {
		req := Dispatch{ProjectID: owner, Harness: tc.harness, Skill: "shipit-shape"}
		got := ProjectPrompt(req, doc, "")
		if got != tc.marker+"shipit-shape "+brief {
			t.Fatalf("%s installed prompt = %q", tc.harness, got)
		}
		req.Inline, req.SkillDigest = true, doc.Digest()
		got = ProjectPrompt(req, doc, "")
		if !strings.Contains(got, "not installed in "+tc.harness.Name()) ||
			!strings.Contains(got, "<shipit-skill name=\"shipit-shape\">\n"+doc.Text()+"\n</shipit-skill>") || !strings.HasSuffix(got, brief) {
			t.Fatalf("%s inline prompt = %q", tc.harness, got)
		}
		req.Skill = ""
		got = ProjectPrompt(req, skills.Document{}, "Custom input")
		if got != brief+"\n\nCustom input" {
			t.Fatalf("%s custom prompt = %q", tc.harness, got)
		}
	}
	for _, invalid := range []string{"", " ", " -option", strings.Repeat("é", 2001), "say\x00no"} {
		if ValidProjectPrompt(invalid) {
			t.Fatal("accepted invalid prompt")
		}
	}
	if !ValidProjectPrompt(strings.Repeat("é", 2000)) {
		t.Fatal("rejected a valid 4000-byte prompt")
	}
}

func TestProjectSessionConversationsReviewTheirOwnSubject(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.hasData = true
	m.saved.flow.ProjectID = owner
	live := running("", Codex, "shipit-session-codex-1", time.Minute)
	live.Labels.Conversation = "codex-conversation"
	task := running(f.value.ID, Claude, "shipit-card-claude-1", time.Minute)
	task.Labels.Conversation = "claude-conversation"
	m.SetSessions(&fakeSessions{items: []sessionhost.Session{task, live}}, "")
	m.Update(m.listSessions()())
	m.SetConversations(func(_ context.Context, gotOwner project.ID, task tracking.TaskID) ([]conversations.Conversation, error) {
		if gotOwner != owner || task != "" {
			t.Fatalf("project sessions queried a card: %q %q", gotOwner, task)
		}
		return []conversations.Conversation{
			{Harness: "claude", ID: "claude-conversation", Dir: "/project/main", Updated: fakeNow, Summary: "a prior conversation"},
			{Harness: "codex", ID: "codex-conversation", Dir: "/project/linked", Updated: fakeNow, Summary: "the live conversation"},
		}, nil
	})
	drain(m, m.boardKey("S"))
	contains(t, visible(m), "2 conversations")
	drain(m, m.detailKey("v"))
	heading, _ := m.helpKeys()
	equal(t, heading, "Project session conversations")
	contains(t, visible(m), "the live conversation")
	contains(t, visible(m), "● Codex")
	if strings.Contains(visible(m), "Daemon-recorded native runs") {
		t.Fatal("project conversations exposed card-native workflows")
	}
	m.detailKey("enter")
	contains(t, visible(m), "Resume Claude conversation")
	quits(t, m.detailKey("enter"))
	equal(t, m.Reopen().ProjectID, owner)
	equal(t, m.Reopen().TaskID, "")
	equal(t, m.Reopen().Phase, "")
	equal(t, m.Reopen().Conversation.Dir, "/project/main")
	m.ReturnFromNative(nil, "")
	drain(m, m.resume)
	m.detailKey("down")
	quits(t, m.detailKey("enter"))
	equal(t, m.Reattach().ID, live.ID)
	m.ReturnDetached(live)
	drain(m, m.resume)
	m.detailKey("esc")
	contains(t, visible(m), "Running sessions")
	m.detailKey("esc")
	contains(t, visible(m), "sessions ●1")
}

func TestProjectSessionPanelReloadsAndScrolls(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.hasData = true
	m.SetProjectDispatchCheck(func(_ project.ID, _ Harness) (string, string) { return "", "No registered repository" })
	m.SetSessions(nil, "Foreground only")
	m.SetLaunchNote(func(Harness) string { return "Harness fixture launch note" })
	drain(m, m.boardKey("S"))
	m.SetConversations(func(context.Context, project.ID, tracking.TaskID) ([]conversations.Conversation, error) {
		return nil, nil
	})
	contains(t, visible(m), "Foreground only")
	contains(t, visible(m), "Harness fixture launch note")

	m.detailKey("right")
	m.detailKey("up")
	m.detailKey("pgdown")
	drain(m, m.detailKey("r"))
	m.push.dirty, m.detail().loading = true, true
	if cmd := m.flush(); cmd != nil || !m.push.dirty {
		t.Fatal("a pending reload overtook a project session detail load")
	}
	m.push.dirty, m.detail().loading = false, false
	updated := tracking.FlowView{ProjectID: owner, Definition: flow.Definition{Phases: []flow.Phase{
		{Name: "qa", Skills: map[string]string{"shipit-qa": "shipit-qa/SKILL.md"}},
	}}}
	m.save(loaded{location: m.selection, flow: updated})
	m.height, m.width = 15, 190
	contains(t, visible(m), "Choose a phase skill")
	contains(t, visible(m), "No registered repository")
	heading, help := m.helpKeys()
	equal(t, heading, "Sessions")
	contains(t, strings.Join(help, " "), "Choose a phase skill")
	m.detailKey("s")
	heading, _ = m.helpKeys()
	equal(t, heading, "Choose a phase skill")
	m.detailKey("esc")
	drain(m, m.detailKey("v"))
	contains(t, visible(m), "No project session conversations")
}

func TestProjectSessionsChooseAmongMultipleRunningSessions(t *testing.T) {
	f := newInteractionFixture(t)
	m := New(t.Context(), f, owner, false)
	m.hasData = true
	newest := running("", Codex, "shipit-session-codex-1", 0)
	older := running("", Claude, "shipit-session-claude-1", time.Minute)
	newest.Labels.Kind, older.Labels.Kind = "review", "custom"
	host := &fakeSessions{items: []sessionhost.Session{newest, older}}
	m.SetSessions(host, "")
	m.Update(m.listSessions()())
	drain(m, m.boardKey("S"))
	contains(t, visible(m), "Choose a session")
	m.detailKey("r")
	contains(t, visible(m), "review · "+newest.ID)
	contains(t, visible(m), "custom · "+older.ID)
	m.detailKey("down")
	quits(t, m.detailKey("enter"))
	equal(t, m.Reattach().ID, older.ID)
}
