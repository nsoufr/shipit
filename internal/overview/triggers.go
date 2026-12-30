package overview

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

// triggerActor is the audit label of every trigger the overview sends.
const triggerActor = "overview"

// The manual triggers of Task 67, satisfied by daemon.Client.
type phaseRunner interface {
	TriggerRun(context.Context, project.ID, string, tracking.TaskID, uint64, string) (daemon.PhaseRunReceipt, error)
}

type scriptRestarter interface {
	RestartPhaseScript(context.Context, project.ID, string, string) (daemon.ScriptRestartReceipt, error)
}

type watcherRunner interface {
	RunWatchersNow(context.Context, project.ID, string, tracking.TaskID, string) (daemon.WatcherRunReceipt, error)
}

type triggerKind int

const (
	runNow triggerKind = iota
	requeue
	cardWatchers
	toggleAutopilot
	restartScript
	phaseWatchers
)

// trigger is one manual automation of a card or a phase: what its menu
// entry and confirmation show and what it sends. Text fields are safe.
type trigger struct {
	kind     triggerKind
	owner    project.ID
	phase    tracking.Phase
	task     tracking.TaskID
	title    string
	status   tracking.Status
	revision uint64
	// skill and harness name the autopilot run; script the supervised
	// script or the watcher scripts.
	skill, harness, script string
	cards                  int
	enabled                bool
	label, hint            string
	// unavailable is why the overview already knows it cannot run.
	unavailable string
	// requeueFirst runs a failed or complete card now: the daemon claims
	// only queued cards, so the fenced requeue precedes the trigger.
	requeueFirst bool
}

// triggerMenu is the open card or phase menu, or a chosen trigger's
// confirmation when chosen is set.
type triggerMenu struct {
	heading string
	items   []trigger
	index   int
	chosen  bool
}

// triggerDone is the daemon's reply to a confirmed trigger.
type triggerDone struct {
	trigger
	run      daemon.PhaseRunReceipt
	watchers daemon.WatcherRunReceipt
	state    tracking.AutopilotState
	err      error
	// requeued is set when the card was requeued before its trigger.
	requeued bool
}

// cardSubject is the displayed card a card menu acts on.
type cardSubject struct {
	owner    project.ID
	task     tracking.TaskID
	title    string
	phase    tracking.Phase
	status   tracking.Status
	revision uint64
}

func declaredPhase(view tracking.FlowView, phase tracking.Phase) flow.Phase {
	for _, p := range view.Definition.Phases {
		if p.Name == string(phase) {
			return p
		}
	}
	return flow.Phase{}
}

// gate is why no trigger of the phase can run, as far as the overview knows.
func gate(view tracking.FlowView, phase tracking.Phase) string {
	switch {
	case view.ExecutionPaused:
		return "execution paused"
	case !view.PhaseTrusted(string(phase)):
		return "phase not trusted"
	case view.Source == "user" && view.Problem != "":
		return "flow paused"
	}
	return ""
}

func harnessName(name string) string {
	if name == string(Codex) {
		return Codex.Name()
	}
	return Claude.Name()
}

func watcherScripts(p flow.Phase) string {
	scripts := make([]string, len(p.Watchers))
	for i, w := range p.Watchers {
		scripts[i] = safe(w.Script)
	}
	return strings.Join(scripts, ", ")
}

// cardTriggers lists the card menu: run the phase skill now, requeue and
// run the card's watchers, each only when the phase and client offer it.
func (m *Model) cardTriggers(view tracking.FlowView, card cardSubject) []trigger {
	p, blocked := declaredPhase(view, card.phase), gate(view, card.phase)
	base := trigger{owner: card.owner, phase: card.phase, task: card.task, title: card.title, status: card.status, revision: card.revision}
	var items []trigger
	if _, ok := m.reader.(phaseRunner); ok && p.Autopilot != nil {
		t := base
		t.kind, t.skill, t.harness = runNow, safe(p.Autopilot.Skill), harnessName(p.Autopilot.Harness)
		t.label, t.hint, t.unavailable = "Run "+t.skill+" now", "daemon run · "+t.harness, blocked
		_, mover := m.interactions.(cardMover)
		switch {
		case blocked != "" || card.status == tracking.StatusQueued:
		case card.status == tracking.StatusRunning:
			t.unavailable = "already running"
		case mover && (card.status == tracking.StatusFailed || card.status == tracking.StatusComplete):
			t.requeueFirst = true
		default:
			t.unavailable = "only queued, failed or complete cards"
		}
		items = append(items, t)
	}
	if _, ok := m.interactions.(cardMover); ok {
		t := base
		t.kind, t.label, t.hint = requeue, "Requeue in "+phaseName(card.phase), "waits for autopilot order"
		if card.status != tracking.StatusFailed && card.status != tracking.StatusComplete {
			t.unavailable = "only failed or complete cards"
		}
		items = append(items, t)
	}
	if _, ok := m.reader.(watcherRunner); ok && len(p.Watchers) != 0 {
		t := base
		t.kind, t.script = cardWatchers, watcherScripts(p)
		t.label, t.hint, t.unavailable = "Run watchers now", t.script, blocked
		items = append(items, t)
	}
	return items
}

// phaseTriggers lists the phase menu: the autopilot toggle, the script
// restart and the watchers of every card of the phase.
func (m *Model) phaseTriggers(view tracking.FlowView, owner project.ID, phase tracking.Phase, cards int) []trigger {
	p, blocked := declaredPhase(view, phase), gate(view, phase)
	base := trigger{owner: owner, phase: phase}
	var items []trigger
	state, declared := view.Autopilots[string(phase)]
	if _, ok := m.reader.(autopilotToggler); ok && declared {
		t := base
		t.kind, t.enabled, t.revision = toggleAutopilot, state.Enabled, state.Revision
		t.label = "Turn autopilot on"
		if state.Enabled {
			t.label = "Turn autopilot off"
		}
		items = append(items, t)
	}
	if _, ok := m.reader.(scriptRestarter); ok && p.Autopilot != nil && p.Autopilot.Script != "" {
		t := base
		t.kind, t.script = restartScript, safe(p.Autopilot.Script)
		t.label, t.hint, t.unavailable = "Restart script", t.script, blocked
		// A paused flow pauses the autopilot, which is what stops the script.
		switch label := view.AutopilotLabel(phase); {
		case blocked != "" && blocked != "flow paused":
		case label == "off":
			t.unavailable = "autopilot is off"
		case label != "on":
			t.unavailable = "autopilot paused"
		}
		items = append(items, t)
	}
	if _, ok := m.reader.(watcherRunner); ok && len(p.Watchers) != 0 {
		t := base
		t.kind, t.script, t.cards = phaseWatchers, watcherScripts(p), cards
		t.label, t.hint, t.unavailable = "Run watchers now", t.script+" · "+countLabel(cards, "card"), blocked
		items = append(items, t)
	}
	return items
}

// available reports whether a menu entry can be chosen.
func available(t trigger) bool {
	return t.unavailable == ""
}

// selectedCard is the selected board card as a card menu subject.
func (m *Model) selectedCard() (cardSubject, bool) {
	cards := m.cards()
	i := slices.IndexFunc(cards, m.selected)
	if !m.hasData || i < 0 {
		return cardSubject{}, false
	}
	c := cards[i]
	return cardSubject{m.selection.owner, c.TaskID, safe(c.Title), c.phase, c.Status, c.Revision}, true
}

// openMenu opens a menu with its first available entry selected.
func (m *Model) openMenu(heading string, items []trigger) {
	if len(items) == 0 || m.triggerPending {
		return
	}
	menu := &triggerMenu{heading: heading, items: items, index: -1}
	menu.index = slices.IndexFunc(items, func(t trigger) bool { return t.unavailable == "" })
	m.menu = menu
}

func (m *Model) cardHeading(card cardSubject) string {
	return paint("Run for "+ansi.Truncate(card.title, 60, "…"), sgrBold) + m.tint(" "+shortID(card.task), toneDim)
}

// openCardMenu opens the Shift+R menu of the selected board card. A card
// with no entry to choose gets a flash instead of an empty menu.
func (m *Model) openCardMenu() tea.Cmd {
	card, ok := m.selectedCard()
	if !ok || m.loadErr != nil {
		return nil
	}
	items := m.cardTriggers(m.saved.flow, card)
	if !slices.ContainsFunc(items, available) {
		return m.showFlash("Shift+R · nothing to run for this card")
	}
	m.openMenu(m.cardHeading(card), items)
	return nil
}

// openDetailMenu opens the Shift+R menu of the open task.
func (m *Model) openDetailMenu(d *detailState) {
	t := d.data.task
	card := cardSubject{d.owner, t.ID, safe(t.Title), t.Phase, t.Status, t.Revision}
	m.openMenu(m.cardHeading(card), m.cardTriggers(d.flow, card))
}

// phaseCards is the number of cards of a phase on the current data: the
// whole-project count when the daemon supplied one, else this page.
func (m *Model) phaseCards(phase tracking.Phase) int {
	if n, ok := m.saved.board.PhaseCounts[phase]; ok {
		return n
	}
	n := 0
	for _, card := range m.cards() {
		if card.phase == phase {
			n++
		}
	}
	return n
}

// openPhaseMenu opens the Shift+A menu of the open phase, or the selected
// card's phase on the Overview tab. A phase without automations gets a
// flash instead.
func (m *Model) openPhaseMenu() tea.Cmd {
	if !m.hasData {
		return nil
	}
	phase, view := m.autopilotPhase(), m.saved.flow
	items := m.phaseTriggers(view, m.selection.owner, phase, m.phaseCards(phase))
	if len(items) == 0 {
		return m.showFlash("Shift+A · " + ansi.Truncate(phaseName(phase), phaseWordCap, "…") + " has no autopilot, scripts or watchers")
	}
	heading := paint(phaseName(phase)+" automations", sgrBold)
	if label := view.AutopilotLabel(phase); label != "" {
		heading += m.tint(" · autopilot "+label, toneDim)
	}
	m.openMenu(heading, items)
	return nil
}

func (m *Model) autopilotPhase() tracking.Phase {
	if m.selection.phase > 0 {
		return m.tabPhases()[m.selection.phase-1]
	}
	return m.cardPhase
}

// menuKey handles every key while a menu or its confirmation is open.
func (m *Model) menuKey(key string) tea.Cmd {
	menu := m.menu
	switch {
	case key == "esc":
		m.menu = nil
		return nil
	case key == "q":
		return tea.Quit
	case menu.chosen:
		if key == "y" {
			m.menu = nil
			return m.submitTrigger(menu.items[menu.index])
		}
		return nil
	}
	available := []int{}
	for i, t := range menu.items {
		if t.unavailable == "" {
			available = append(available, i)
		}
	}
	at := slices.Index(available, menu.index)
	switch digit := keyDigit(key); {
	case digit != 0 && digit <= len(available):
		menu.index, menu.chosen = available[digit-1], true
	case key == "enter" && at >= 0:
		menu.chosen = true
	case (key == "up" || key == "down") && at >= 0:
		menu.index = available[move(at, len(available), key)]
	}
	return nil
}

func (m *Model) submitTrigger(t trigger) tea.Cmd {
	m.triggerPending = true
	reader, interactions := m.reader, m.interactions
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		done := triggerDone{trigger: t}
		phase := string(t.phase)
		switch t.kind {
		case runNow:
			revision := t.revision
			if t.requeueFirst {
				receipt, err := interactions.(cardMover).MoveCard(ctx, t.owner, t.task, t.revision, tracking.CardUpdate{
					Phase: t.phase, Status: tracking.StatusQueued, Actor: triggerActor, Summary: "Requeue the card to run it now from the overview."})
				if err != nil {
					done.err = err
					return done
				}
				done.requeued, revision = true, receipt.Task.Revision
			}
			done.run, done.err = reader.(phaseRunner).TriggerRun(ctx, t.owner, phase, t.task, revision, triggerActor)
		case requeue:
			_, done.err = interactions.(cardMover).MoveCard(ctx, t.owner, t.task, t.revision, tracking.CardUpdate{
				Phase: t.phase, Status: tracking.StatusQueued, Actor: triggerActor, Summary: "Requeue the card from the overview."})
		case cardWatchers, phaseWatchers:
			done.watchers, done.err = reader.(watcherRunner).RunWatchersNow(ctx, t.owner, phase, t.task, triggerActor)
		case toggleAutopilot:
			done.state, done.err = reader.(autopilotToggler).ToggleAutopilot(ctx, t.owner, phase, t.revision)
		default:
			_, done.err = reader.(scriptRestarter).RestartPhaseScript(ctx, t.owner, phase, triggerActor)
		}
		return done
	}
}

// acceptTrigger shows the result line and reloads what it changed.
func (m *Model) acceptTrigger(msg triggerDone) tea.Cmd {
	m.triggerPending = false
	if msg.owner != m.selection.owner {
		return nil
	}
	m.say(m.triggerResult(msg))
	if msg.kind == toggleAutopilot && msg.err == nil && m.saved.flow.Autopilots != nil {
		m.saved.flow.Autopilots[string(msg.phase)] = msg.state
	}
	cmd := m.load()
	if len(m.details) != 0 {
		cmd = tea.Batch(cmd, m.refreshDetail())
	}
	return cmd
}

func (m *Model) triggerResult(msg triggerDone) string {
	if msg.err != nil {
		text := actionOutcome(msg.err, "")
		if errors.Is(msg.err, daemon.ErrPhaseCapacity) {
			text = phaseName(msg.phase) + " has no free slot"
		}
		if msg.requeued {
			text = fmt.Sprintf("%s queued in %s, not started: %s", ansi.Truncate(msg.title, 40, "…"), phaseName(msg.phase), text)
		}
		return m.tint("✕ "+text, toneFailure)
	}
	title := ansi.Truncate(msg.title, 40, "…")
	var text string
	switch msg.kind {
	case runNow:
		text = fmt.Sprintf("%s started on %s · run %s", msg.skill, title, shortText(string(msg.run.RunID)))
	case requeue:
		text = fmt.Sprintf("%s queued in %s · retry state reset", title, phaseName(msg.phase))
	case cardWatchers, phaseWatchers:
		text = fmt.Sprintf("%s started for %s · %d already running", msg.script, countLabel(msg.watchers.Started, "card"), msg.watchers.Running)
	case toggleAutopilot:
		text = phaseName(msg.phase) + " autopilot off"
		if msg.state.Enabled {
			text = phaseName(msg.phase) + " autopilot on"
		}
	default:
		text = msg.script + " restarted"
	}
	return m.tint("✓ "+text, toneSuccess)
}

// menuLines draws the open menu, or the chosen trigger's confirmation box.
func (m *Model) menuLines() []string {
	menu := m.menu
	if menu.chosen {
		return m.triggerBox(menu.items[menu.index])
	}
	lines := []string{menu.heading}
	width := 0
	for _, t := range menu.items {
		width = max(width, ansi.StringWidth(t.label))
	}
	digit := 0
	for i, t := range menu.items {
		if t.unavailable != "" {
			lines = append(lines, m.tint("      "+t.label+" · "+t.unavailable, toneDim))
			continue
		}
		digit++
		mark := "  "
		if i == menu.index {
			mark = m.tint("›", toneAccent) + " "
		}
		line := mark + m.tint(fmt.Sprintf("[%d]", digit), toneAccent, sgrBold) + " " + t.label
		if t.hint != "" {
			line += strings.Repeat(" ", width-ansi.StringWidth(t.label)+3) + m.tint(t.hint, toneDim)
		}
		lines = append(lines, line)
	}
	switch digit {
	case 0:
		lines = append(lines, m.keyHints("esc", "cancel"))
	case 1:
		lines = append(lines, m.keyHints("1", "choose", "esc", "cancel"))
	default:
		lines = append(lines, m.keyHints(fmt.Sprintf("1–%d", digit), "choose", "esc", "cancel"))
	}
	return lines
}

// triggerRows are the labelled rows of a trigger's confirmation.
func (t trigger) rows() [][2]string {
	var rows [][2]string
	if t.task != "" {
		rows = append(rows, [2]string{"Subject", t.title}, [2]string{"", fmt.Sprintf("%s · rev %d", safe(string(t.task)), t.revision)})
	} else if t.kind == toggleAutopilot {
		rows = append(rows, [2]string{"Subject", fmt.Sprintf("%s · autopilot rev %d", phaseName(t.phase), t.revision)})
	} else {
		rows = append(rows, [2]string{"Subject", phaseName(t.phase) + " phase"})
	}
	phase := phaseName(t.phase)
	switch t.kind {
	case runNow:
		if t.requeueFirst {
			rows = append(rows, [2]string{"Move", fmt.Sprintf("%s · %s → %s · queued", phase, safe(string(t.status)), phase)})
		}
		rows = append(rows, [2]string{"Starts", t.harness + " · " + t.skill + " · " + phase})
	case requeue:
		rows = append(rows, [2]string{"Move", fmt.Sprintf("%s · %s → %s · queued", phase, safe(string(t.status)), phase)},
			[2]string{"Resets", "retry state"})
	case cardWatchers:
		rows = append(rows, [2]string{"Runs", t.script + " for " + shortID(t.task)})
	case phaseWatchers:
		rows = append(rows, [2]string{"Runs", t.script + " for " + countLabel(t.cards, "card")})
	case toggleAutopilot:
		change := "off → on"
		if t.enabled {
			change = "on → off"
		}
		rows = append(rows, [2]string{"Autopilot", change})
	default:
		rows = append(rows, [2]string{"Stops", t.script}, [2]string{"Starts", t.script + " with its crash backoff reset"})
	}
	return append(rows, [2]string{"Check", "the daemon re-checks this subject before it applies"})
}

// triggerBox is the confirmation of one trigger: the confirmation box width
// on wide terminals and the terminal width less two on narrow ones.
func (m *Model) triggerBox(t trigger) []string {
	outer := min(confirmationWidth, m.width)
	if m.width < sidebarThreshold {
		outer = m.width - 2
	}
	outer = max(12, outer)
	inner := outer - 4
	title := ansi.Truncate(t.label, outer-6, "…")
	lines := []string{"┌─ " + paint(title, sgrBold) + " " + strings.Repeat("─", outer-5-ansi.StringWidth(title)) + "┐"}
	add := func(content string) {
		lines = append(lines, "│ "+content+strings.Repeat(" ", max(0, inner-ansi.StringWidth(content)))+" │")
	}
	for _, row := range t.rows() {
		for i, part := range strings.Split(wrapWords(row[1], max(1, inner-10)), "\n") {
			label := strings.Repeat(" ", 10)
			if i == 0 && row[0] != "" {
				label = paint(fmt.Sprintf("%-10s", row[0]), sgrFaint)
			}
			add(label + part)
		}
	}
	add("")
	add(paint("y", sgrBold) + " confirm   " + paint("esc", sgrBold) + " cancel")
	return append(lines, "└"+strings.Repeat("─", outer-2)+"┘")
}

// menuKeys is the strip's Keys row while a menu is open.
func (m *Model) menuKeys() string {
	if m.menu.chosen {
		return m.keyHints("y", "confirm", "esc", "cancel", "?", "keys")
	}
	return m.keyHints("⏎", "choose", "esc", "cancel", "?", "keys")
}

// detailTriggers are the open task's available card triggers, offered in
// its Actions row.
func (m *Model) detailTriggers(d *detailState) []intent {
	t := d.data.task
	var items []intent
	for _, tr := range m.cardTriggers(d.flow, cardSubject{d.owner, t.ID, safe(t.Title), t.Phase, t.Status, t.Revision}) {
		if tr.unavailable == "" {
			items = append(items, intent{label: tr.label, trigger: &tr})
		}
	}
	return items
}
