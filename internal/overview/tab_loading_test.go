package overview

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/tracking"
)

func tabLoadingReader() *flowFixtureReader {
	return &flowFixtureReader{view: tracking.FlowView{
		Source: "user",
		Definition: flow.Definition{
			Phases: []flow.Phase{{Name: "intake"}, {Name: "verify"}, {Name: "release"}}, Done: "release",
		},
		Autopilots: map[string]tracking.AutopilotState{
			"intake": {Enabled: true, Revision: 11}, "verify": {Revision: 12},
		},
	}}
}

func TestPhaseTabLoadsKeepLabelsAcrossRapidNavigation(t *testing.T) {
	for _, height := range []int{24, 30} {
		for _, width := range []int{42, 120} {
			t.Run(fmt.Sprintf("%dx%d", width, height), func(t *testing.T) {
				r := tabLoadingReader()
				revision := 0
				r.board = func(_ context.Context, request tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
					counts := map[tracking.Phase]int{
						"overview": 104 + revision, "intake": 12 + revision, "verify": 90 + revision, "release": 1,
					}
					card := tracking.OverviewCard{TaskID: "card", Title: "Card in " + string(request.Phase), Phase: request.Phase, Status: tracking.StatusQueued}
					return tracking.OverviewSnapshot{OverviewRequest: request, Name: "Flow fixture", At: boardAt,
						PhaseCounts: counts, Cards: []tracking.OverviewCard{card}}, nil
				}
				m := New(t.Context(), r, owner, false)
				_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: height})
				apply(m, m.load())
				contains(t, plainView(m), "Overview 104")
				contains(t, plainView(m), "Card in overview")

				first := key(m, tea.KeyTab, 0)
				contains(t, plainView(m), "intake · autopilot on 12")
				// Give the superseded read different metadata. Until the active
				// tab's reply, only the displayed snapshot's labels should appear.
				revision, r.view.ExecutionPaused = 1, true
				superseded := first()
				revision, r.view.ExecutionPaused = 0, false

				equal(t, key(m, tea.KeyTab, 0) == nil, true)
				equal(t, key(m, tea.KeyTab, tea.ModShift) == nil, true)
				contains(t, plainView(m), "intake · autopilot on 12")
				equal(t, key(m, tea.KeyTab, 0) == nil, true)

				_, pending := screen(t, m)
				contains(t, pending[0], "Loading…")
				frame := strings.Join(pending, "\n")
				contains(t, frame, "verify · autopilot off 90")
				if strings.Contains(frame, "Card in ") {
					t.Fatalf("card from previous tab still on screen: %q", frame)
				}

				tabRows := 1
				if height >= outlinedTabsHeight {
					tabRows = 3
				}
				_, follow := m.Update(superseded)
				_, waiting := screen(t, m)
				if !slices.Equal(waiting, pending) {
					t.Fatalf("superseded response changed the loading frame:\n%s", strings.Join(waiting, "\n"))
				}
				apply(m, follow)
				_, ready := screen(t, m)
				if !slices.Equal(ready[1:1+tabRows], pending[1:1+tabRows]) {
					t.Fatalf("unchanged labels reflowed on load:\n%s\n%s", strings.Join(pending[1:1+tabRows], "\n"), strings.Join(ready[1:1+tabRows], "\n"))
				}
				contains(t, ready[0], "live")
				contains(t, strings.Join(ready, "\n"), "Card in verify")

				// A changed snapshot can widen the tab normally.
				back := key(m, tea.KeyTab, tea.ModShift)
				contains(t, plainView(m), "intake · autopilot on 12")
				revision, r.view.ExecutionPaused = 88, true
				apply(m, back)
				contains(t, plainView(m), "intake · autopilot paused 100")
				contains(t, plainView(m), "Card in intake")
			})
		}
	}
}

type tabLoadingActions struct {
	*flowFixtureReader
	autopilotToggler
}

func TestPhaseTabLoadMetadataHasNoCardOrActionAuthority(t *testing.T) {
	r := tabLoadingReader()
	var readErr error
	r.board = func(_ context.Context, request tracking.OverviewRequest) (tracking.OverviewSnapshot, error) {
		return tracking.OverviewSnapshot{OverviewRequest: request, Name: "Flow fixture", At: boardAt, Next: "next",
			PhaseCounts: map[tracking.Phase]int{"intake": 12, "verify": 90},
			Cards:       []tracking.OverviewCard{{TaskID: "old-card", Title: "Selected fixture", Phase: request.Phase, Status: tracking.StatusQueued}},
		}, readErr
	}
	m := New(t.Context(), tabLoadingActions{r, autopilotReader{}}, owner, false)
	m.interactions = newInteractionFixture(t)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 120, Height: 24})
	apply(m, m.load())
	contains(t, plainView(m), "Selected fixture")

	// Paging keeps its existing loading behavior.
	page := key(m, tea.KeyPgDown, 0)
	contains(t, plainView(m), "Loading…")
	if strings.Contains(plainView(m), "autopilot") || strings.Contains(plainView(m), "intake 12") {
		t.Fatalf("page load showed labels from the previous page: %q", plainView(m))
	}
	apply(m, page)
	equal(t, m.saved.cursor, "next")

	cmd := key(m, tea.KeyTab, 0)
	equal(t, len(m.pages), 0)
	contains(t, plainView(m), "intake · autopilot on 12")
	for _, k := range []rune{tea.KeyEnter, 's', 'c', 'A', tea.KeyPgDown} {
		if key(m, k, 0) != nil {
			t.Fatalf("key %q used the previous tab's data", k)
		}
	}
	equal(t, m.card, "")
	equal(t, len(m.details), 0)

	readErr = daemon.ErrUnavailable
	apply(m, cmd)
	failed := plainView(m)
	contains(t, failed, "daemon disconnected")
	if strings.Contains(failed, "autopilot") || strings.Contains(failed, "intake 12") || strings.Contains(failed, "Selected fixture") {
		t.Fatalf("failed load showed retained data: %q", failed)
	}

	readErr = nil
	apply(m, key(m, 'r', 0))
	equal(t, m.saved.cursor, "")
	contains(t, plainView(m), "intake · autopilot on 12")
	contains(t, plainView(m), "Selected fixture")

	// Leave the project with an old tab read in flight.
	old := key(m, tea.KeyTab, 0)
	m.open(location{owner: another})
	other := plainView(m)
	contains(t, other, "Loading…")
	if strings.Contains(other, "intake") || strings.Contains(other, "Overview 102") {
		t.Fatalf("new project showed the old project's labels: %q", other)
	}
	if apply(m, old) == nil {
		t.Fatal("discarded old read did not schedule the new project's load")
	}
	equal(t, plainView(m), other)
}
