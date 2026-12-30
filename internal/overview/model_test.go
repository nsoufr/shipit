package overview

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

var owner = project.ID(strings.Repeat("a", 64))
var another = project.ID(strings.Repeat("b", 64))

type fakeReader struct {
	board    func(context.Context, tracking.OverviewRequest) (tracking.OverviewSnapshot, error)
	projects func(context.Context, tracking.PageRequest) (tracking.Page[tracking.Project], error)
}

func (r fakeReader) Overview(ctx context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
	return r.board(ctx, q)
}

func (r fakeReader) ListProjects(ctx context.Context, q tracking.PageRequest) (tracking.Page[tracking.Project], error) {
	return r.projects(ctx, q)
}

func contains(t *testing.T, text, part string) {
	t.Helper()
	if !strings.Contains(text, part) {
		t.Fatalf("missing %q in %q", part, text)
	}
}

func key(m *Model, code rune, mod tea.KeyMod) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg{Code: code, Mod: mod})
	return cmd
}

// plainView is the visible text with styling removed.
func plainView(m *Model) string {
	return ansi.Strip(m.View().Content)
}

func apply(m *Model, cmd tea.Cmd) tea.Cmd {
	_, next := m.Update(cmd())
	return next
}

func TestOverviewModelRefreshAndNavigation(t *testing.T) {
	cards := []tracking.OverviewCard{
		{TaskID: "one", Title: "One", Status: tracking.StatusQueued},
		{TaskID: "two", Title: "Two", Status: tracking.StatusQueued},
		{TaskID: "three", Title: "Three", Status: tracking.StatusRunning},
	}
	var fail error
	var called tracking.OverviewRequest
	reader := fakeReader{board: func(ctx context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("unbounded daemon read")
		}
		called = q
		return tracking.OverviewSnapshot{OverviewRequest: q, Name: "Fixture", Cards: cards, Next: "more"}, fail
	}}
	m := New(t.Context(), reader, owner, false)
	m.selection.phase = 1
	contains(t, m.View().Content, "Loading")
	initial := m.Init()().(tea.BatchMsg)
	apply(m, initial[0])
	if _, ok := initial[1]().(refreshTick); !ok {
		t.Fatal("initial refresh did not schedule a tick")
	}
	// Running acts before Queued, so the first card in display order is three.
	equal(t, m.card, "three")
	contains(t, plainView(m), "◐ Running 1")
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyDown, 0)
	equal(t, m.card, "two")
	cards[0], cards[1] = cards[1], cards[0]
	cards[0].Status = tracking.StatusBlocked
	apply(m, key(m, 'r', 0))
	// The selection follows the task ID into its new section.
	equal(t, m.card, "two")
	contains(t, plainView(m), "■ Blocked 1")
	contains(t, plainView(m), "two · Backlog · Blocked · rev 0")
	cards = cards[1:]
	apply(m, key(m, 'r', 0))
	contains(t, plainView(m), "No card selected")
	equal(t, m.card, "")
	key(m, tea.KeyRight, 0)
	equal(t, m.card, "three")
	key(m, tea.KeyRight, 0)
	key(m, tea.KeyRight, 0)
	equal(t, m.card, "one")
	key(m, tea.KeyLeft, 0)
	key(m, tea.KeyUp, 0)
	equal(t, m.card, "three")
	m.card = ""
	key(m, tea.KeyUp, 0)
	key(m, tea.KeyPgUp, 0)
	key(m, 'x', 0)
	// Change phase twice with the first request in flight. That reply must
	// never be rendered in the later phase.
	first := key(m, tea.KeyTab, 0)
	if cmd := key(m, tea.KeyTab, 0); cmd != nil {
		t.Fatal("concurrent board request")
	}
	second := apply(m, first)
	if called.Phase != tracking.PhaseShaping || m.hasData {
		t.Fatal("out-of-order response replaced active phase")
	}
	apply(m, second)
	if called.Phase != tracking.PhaseBuild {
		t.Fatalf("wrong requested phase %s", called.Phase)
	}
	apply(m, key(m, tea.KeyTab, tea.ModShift))
	contains(t, m.View().Content, paint(" Shaping ", sgrReverse, sgrBold))
	apply(m, key(m, tea.KeyPgDown, 0))
	contains(t, plainView(m), "‹ p2 ›")
	if called.After != "more" {
		t.Fatal("continuation was not used")
	}
	apply(m, key(m, tea.KeyPgUp, 0))
	contains(t, plainView(m), "p1 ›")
	fail = daemon.ErrUnavailable
	apply(m, key(m, 'r', 0))
	contains(t, plainView(m), "✕ daemon disconnected · stale since 00:00:00Z")
	fail = errors.New("secret provider error")
	apply(m, key(m, 'r', 0))
	contains(t, plainView(m), "✕ snapshot unavailable")
	if strings.Contains(m.View().Content, "secret") {
		t.Fatal("rendered raw error")
	}
	fail = nil
	_, cmd := m.Update(refreshTick{})
	batch := cmd().(tea.BatchMsg)
	apply(m, batch[0])
	contains(t, m.View().Content, "Fixture")
	if m.loadErr != nil || key(m, 'q', 0) == nil || key(m, 'c', tea.ModCtrl) == nil {
		t.Fatal("refresh/quit transitions failed")
	}
}

func TestOverviewPickerAndViewport(t *testing.T) {
	projects := []tracking.Project{{ID: owner, Name: "Alpha"}, {ID: another, Name: "Beta"}}
	reader := fakeReader{
		board: func(ctx context.Context, q tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
			return tracking.OverviewSnapshot{}, tracking.ErrNotFound
		},
		projects: func(ctx context.Context, q tracking.PageRequest) (tracking.Page[tracking.Project], error) {
			if q.Cursor == "next" {
				return tracking.Page[tracking.Project]{}, nil
			}
			return tracking.Page[tracking.Project]{Items: projects, NextCursor: "next"}, nil
		},
	}
	m := New(t.Context(), reader, owner, true)
	apply(m, apply(m, m.load()))
	contains(t, m.View().Content, "Shipit  /  Projects")
	key(m, tea.KeyDown, 0)
	contains(t, plainView(m), "› Beta")
	apply(m, key(m, tea.KeyPgDown, 0))
	contains(t, plainView(m), "‹ p2")
	apply(m, key(m, tea.KeyPgUp, 0))
	key(m, tea.KeyDown, 0)
	apply(m, key(m, tea.KeyEnter, 0))
	contains(t, plainView(m), "✕ project is not registered")
	apply(m, key(m, 'p', 0))
	projects = nil
	apply(m, key(m, 'r', 0))
	contains(t, plainView(m), "p1 ›")
	// Esc does nothing in the picker; p reloads its first page.
	if key(m, tea.KeyEsc, 0) != nil {
		t.Fatal("Esc acted in the picker")
	}
	apply(m, key(m, 'p', 0))
	key(m, tea.KeyDown, 0)
	key(m, tea.KeyEnter, 0)
	projects = []tracking.Project{{ID: owner, Name: "Alpha"}}
	m.project = owner
	apply(m, key(m, 'r', 0))
	if m.project != owner {
		t.Fatal("refresh moved picker focus")
	}
	m.save(loaded{projects: tracking.Page[tracking.Project]{}})
	if m.project != "" {
		t.Fatal("removed picker selection was retained")
	}
	contains(t, m.View().Content, "No registered projects")
	m.loadErr = daemon.ErrUnavailable
	contains(t, plainView(m), "✕ daemon disconnected · showing stale list")
	m.hasData = false
	if strings.ContainsAny(plainView(m), "‹›") {
		t.Fatal("unavailable picker showed a fabricated page")
	}
	_, _ = m.Update(tea.WindowSizeMsg{Width: 8, Height: 1})
	contains(t, m.View().Content, "Terminal")
	_, _ = m.Update(tea.WindowSizeMsg{Width: 99999, Height: 99999})
	if m.width != 190 || m.height != 70 {
		t.Fatal("viewport unbounded")
	}

	done, cancel := context.WithCancel(t.Context())
	cancel()
	m = New(done, fakeReader{board: func(ctx context.Context, _ tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		return tracking.OverviewSnapshot{}, ctx.Err()
	}}, owner, false)
	apply(m, m.load())
	if !errors.Is(m.loadErr, context.Canceled) {
		t.Fatal("view request was not canceled")
	}
}

func TestOverviewSafeUnicodeAndMetricStates(t *testing.T) {
	m := New(t.Context(), fakeReader{}, owner, false)
	m.selection.phase = 1
	cards := []tracking.OverviewCard{
		{TaskID: "a", Title: "Esc\x1b]0;ignored\a\n\u202e日 👩‍💻", Status: tracking.StatusFailed, Summary: "Monitoring · next Jan 03 04:05Z"},
	}
	for range 30 {
		cards = append(cards, tracking.OverviewCard{TaskID: "b", Title: strings.Repeat("日", 300), Status: tracking.StatusFailed})
	}
	report := &tracking.MetricsReport{MetricsQuery: tracking.MetricsQuery{To: time.Unix(1700000000, 0)}}
	cards[0].Attention = true
	m.save(loaded{board: tracking.OverviewSnapshot{Name: "A\u202E漢字", Cards: cards, Metrics: report}})
	contains(t, m.View().Content, "Metrics catching up")
	report.CaughtUp, report.MetricsValues = true, &tracking.MetricsValues{}
	report.HistoryGaps = 1
	contains(t, plainView(m), "7d Phase exits 0   Queued 0")
	contains(t, plainView(m), "Queued 0   ! gaps   m metrics")
	contains(t, m.View().Content, "Monitoring · next")
	contains(t, plainView(m), "\n▌ ! Esc")
	contains(t, m.View().Content, "\x1b[7m ! Esc")
	m.loadErr = daemon.ErrUnavailable
	contains(t, plainView(m), "! gaps   stale")
	for width := 20; width <= 190; width += 7 {
		_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: 8})
		view := m.View()
		lines := strings.Split(view.Content, "\n")
		// Only the overview's own SGR styling may reach the terminal.
		if !view.AltScreen || len(lines) > 8 || strings.ContainsAny(sgrSequence.ReplaceAllString(view.Content, ""), "\x1b\u202e\a") {
			t.Fatalf("unsafe view: %q", view.Content)
		}
		for _, line := range lines {
			if ansi.StringWidth(line) > width {
				t.Fatalf("line %q wider than %d", line, width)
			}
		}
	}
	m.selection.phase = len(phases)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 20, Height: 12})
	// The selected tab is faint while the snapshot is stale.
	contains(t, m.View().Content, paint(" TAD ", sgrReverse, sgrFaint))
	if out := safe("A\u2028B\u0085C\u2029D\u2066👩‍💻" + strings.Repeat("日", 260)); !strings.HasPrefix(out, "A B C D👩‍💻") || len([]rune(out)) != 256 {
		t.Fatalf("unsafe or unbounded Unicode text %q", out)
	}
}
