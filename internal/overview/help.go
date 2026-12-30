package overview

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/sessionhost"
)

// press routes the key overlay before the current view. The overlay only
// presents keys; it never reads or changes records.
func (m *Model) press(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	// The result line and the undo it offers last until the next key.
	undo := m.undo
	m.say("")
	if undo != nil && key == "u" {
		return m.sendMove(*undo)
	}
	if m.help {
		switch key {
		case "?", "esc":
			m.help = false
		case "q", "ctrl+c":
			return tea.Quit
		case "up":
			m.scrollHelp(-1)
		case "down":
			m.scrollHelp(1)
		case "pgup":
			m.scrollHelp(-m.helpPage())
		case "pgdown":
			m.scrollHelp(m.helpPage())
		}
		return nil
	}
	if key == "?" && !m.typing() {
		m.help, m.helpScroll = true, 0
		return nil
	}
	return m.keyPress(msg)
}

// typing reports whether the search, the move note or a confirmation is
// collecting text, where ? is input.
func (m *Model) typing() bool {
	if m.move != nil {
		return m.move.editing
	}
	if len(m.details) == 0 {
		return m.searching
	}
	c := m.detail().confirmation
	return c != nil && c.chosen && len(c.values) < len(c.inputs)
}

// The key overlay groups the board and task keys under these names. A
// group is a header pair whose description is empty, followed by its keys;
// helpView draws the header bold in the accent tone with a blank row before
// it. Short overlays stay flat.
const (
	groupNavigate = "Navigate"
	groupAct      = "Act"
	groupAutomate = "Automate"
	groupView     = "View"
)

// group returns the header pair and the keys of a group, or nothing for a
// group without keys.
func group(name string, keys ...string) []string {
	if len(keys) == 0 {
		return nil
	}
	return append([]string{name, ""}, keys...)
}

// grouped reports whether a key list carries group headers.
func grouped(keys []string) bool {
	for i := 1; i < len(keys); i += 2 {
		if keys[i] == "" {
			return true
		}
	}
	return false
}

var (
	quitKeys    = []string{"?", "Show or hide keys", "q", "Quit"}
	detailPages = []string{"← →", "Scroll a line", "PgUp / PgDn", "Previous or next page of records, or scroll a page"}
	scrollKeys  = []string{"← →", "Scroll a line", "PgUp / PgDn", "Scroll a page"}
	// dispatchKeys lead the board and task actions; workflow actions under
	// a are decisions, not dispatch.
	dispatchKeys = []string{"s", "Run the phase skill in the harness", "c", "Send a custom prompt to the harness",
		"h", "Switch between Claude and Codex"}
	workflowActions = "Card moves and inbox actions"
	taskActions     = workflowActions + ", or a digit in the action menu"
	// moveTask is g on the task tabs that offer Move card.
	moveTask = "Move the card: pick its phase and status"
	// sessionKeys act on the task's running harness sessions; without one,
	// r reloads.
	sessionKeys = []string{"1–9", "Return to a numbered running session", "x", "End a running or lost session",
		sessionhost.ReturnKeys, "In a background session: return here and leave it running"}
	// reloadKeys close the inbox and artifact views.
	reloadKeys = []string{"r", "Reload"}
)

func (m *Model) helpKeys() (string, []string) {
	if m.batch != nil {
		return "Batch dispatch", []string{"↑ ↓", "Choose a skill or scroll the review and results", "Enter", "Review or start the displayed batch", "Esc", "Close the picker, review or results"}
	}
	if m.move != nil {
		return "Move", []string{"← →", "Previous or next phase", "↑ ↓", "Previous or next status",
			"1–9", "Choose that status without moving the card", "⏎ Enter", "Move the card, unless it is already there",
			"n", "Edit the note; ⏎ moves with it and Esc keeps it", "Esc", "Close without moving"}
	}
	if menu := m.menu; menu != nil {
		if menu.chosen {
			return "Automations", []string{"y", "Confirm the displayed trigger", "Esc", "Cancel"}
		}
		return "Automations", []string{"↑ ↓", "Choose an entry", "1–9 / ⏎ Enter", "Review a numbered or selected entry", "Esc", "Cancel"}
	}
	if len(m.details) == 0 {
		if m.selection.owner == "" {
			return "Projects", []string{"↑ ↓", "Choose a project", "⏎ Enter", "Open the selected project",
				"PgUp / PgDn", "Previous or next page", "r", "Refresh now"}
		}
		return "Board", m.boardHelp()
	}
	d := m.detail()
	if c := d.confirmation; c != nil {
		if !c.chosen {
			if c.skillPicker {
				return "Phase skills", []string{"↑ ↓", "Choose a skill", "1–9 / ⏎", "Review a numbered or selected skill", "Esc", "Cancel"}
			}
			if c.digits() {
				return "Workflow actions", []string{"↑ ↓", "Choose an action", "1–9 / ⏎", "Review the selected action or press a digit", "Esc", "Cancel"}
			}
			return "Workflow actions", []string{"↑ ↓", "Choose a session", "⏎ Enter", "Open or review the selected session", "Esc", "Cancel"}
		}
		if c.items[c.index].reopen.TaskID != "" {
			return "Resume", []string{"⏎ / y", "Resume the conversation in a new session", "↑ ↓ / PgUp / PgDn", "Scroll", "Esc", "Cancel"}
		}
		if c.items[c.index].dispatch.TaskID != "" {
			return "Launch", []string{"⏎ / y", "Open the harness with this request", "h", "Switch between Claude and Codex",
				"↑ ↓ / PgUp / PgDn", "Scroll", "Esc", "Cancel"}
		}
		return "Review", []string{"y", "Confirm the displayed subject", "↑ ↓ / PgUp / PgDn", "Scroll", "Esc", "Cancel"}
	}
	back := []string{"Esc", "Back"}
	switch d.panel {
	case inbox:
		return "Inbox", slices.Concat(
			group(groupNavigate, slices.Concat([]string{"↑ ↓", "Select an entry"}, detailPages, []string{"Esc", "Back to the board"})...),
			group(groupAct, "⏎ Enter", "Read the selected entry"),
			group(groupView, slices.Concat(reloadKeys, quitKeys)...))
	case inboxEntry:
		return "Inbox entry", slices.Concat(
			group(groupNavigate, slices.Concat([]string{"↑ ↓", "Select evidence, or scroll without evidence"}, scrollKeys, back)...),
			group(groupAct, "⏎ Enter", "Preview the selected evidence", "t", "Open the entry's task", "a", workflowActions),
			group(groupView, slices.Concat(reloadKeys, quitKeys)...))
	case versions:
		return "Artifact versions", slices.Concat(
			group(groupNavigate, slices.Concat([]string{"↑ ↓", "Select a version"}, detailPages, back)...),
			group(groupAct, "⏎ Enter", "Preview the selected version"),
			group(groupView, slices.Concat(reloadKeys, quitKeys)...))
	case preview:
		return "Artifact preview", slices.Concat(
			group(groupNavigate, slices.Concat([]string{"↑ ↓ ← →", "Scroll a line", "PgUp / PgDn", "Scroll a page"}, back)...),
			group(groupAct, "a", workflowActions, "g", moveTask),
			group(groupView, slices.Concat(reloadKeys, quitKeys)...))
	}
	return detailTabs[d.panel], m.taskHelp(d)
}

// boardHelp is the grouped key list of the board. A phase tab adds the card
// range keys; Overview has no range.
func (m *Model) boardHelp() []string {
	navigate := []string{"Tab / Shift-Tab", "Next or previous tab: Overview, then each phase", "↑ ↓", "Move through every card and collapsed status",
		"← →", "Jump to the previous or next status", "PgUp / PgDn", "Previous or next page"}
	act := append([]string{"⏎ Enter", "Open the selected task, or expand a collapsed status"}, dispatchKeys[:2]...)
	esc := "Clear the search"
	if m.selection.phase > 0 {
		navigate = append(navigate, "Shift+↑ / Shift+↓", "Extend or shrink a card range")
		act = append(act, "s", "Review one phase skill for the selected range")
		esc += " or the selected range"
	}
	navigate = append(navigate, "Esc", esc, "p", "Choose another project")
	act = append(act, dispatchKeys[2:]...)
	act = append(act, "g", "Move the selected card: pick its phase and status", "u", "Right after a move: move the card back",
		"Shift+R", "Run, requeue or run watchers for the selected card", "Shift+P", "Pin or unpin the selected card")
	return slices.Concat(
		group(groupNavigate, navigate...),
		group(groupAct, act...),
		group(groupAutomate, "Shift+A", "Autopilot, script and watchers of this or the card’s phase", "i", "Open the project inbox"),
		group(groupView, slices.Concat([]string{"Space", "Collapse or expand the selected status", "Shift+F", "Search this tab; Overview searches every phase",
			"m", "Expand or collapse metrics", "r", "Refresh now"}, quitKeys)...))
}

// taskHelp is the grouped key list of a task tab. Session keys act, so
// they are under Act with the dispatch keys; a task tab has nothing to
// automate, so that group is absent.
func (m *Model) taskHelp(d *detailState) []string {
	navigate := []string{"Tab / Shift-Tab", "Next or previous tab", "↑ ↓", "Select a record, or scroll without records"}
	navigate = append(navigate, detailPages...)
	var act, view []string
	switch d.panel {
	case summary:
		navigate = append([]string{"Tab / Shift-Tab", "Next or previous tab", "↑ ↓", "Select a section header"}, scrollKeys...)
		view = []string{"Space / ⏎ Enter", "Collapse or expand the selected section", "+ / -", "Expand or collapse every section"}
	case artifacts:
		act = []string{"⏎ Enter", "Preview the selected version"}
		view = []string{"v", "Browse versions of the selected artifact"}
	case talks:
		act = []string{"⏎ / r", "Attach to the selected conversation, or review resuming it",
			"", "Autopilot: resumes once its run is ready; none when released",
			"", "A daemon run attaches while it runs, else reviews resuming"}
	}
	navigate = append(navigate, "A", "Below 100 columns: expand or fold the agent sidebar", "Esc", "Back")
	if d.panel != artifacts {
		view = append(view, "v", "Open Conversations from every task tab except Artifacts")
	}
	// The dispatch keys, with how a digit picks a skill on a second row.
	act = slices.Concat(act, dispatchKeys[:2], []string{"", "A digit in the skill picker chooses a skill"}, dispatchKeys[2:], sessionKeys)
	if d.panel != talks {
		act = append(act, "r", "Return or reload: one session returns, none reloads", "", "+N more · r lists all chooses from every running session")
	}
	act = append(act, "a", taskActions)
	if d.panel == summary {
		act = append(act, "g", moveTask)
	}
	act = append(act, "Shift+R", "Run, requeue or run watchers for this card")
	return slices.Concat(group(groupNavigate, navigate...), group(groupAct, act...), group(groupView, slices.Concat(view, quitKeys)...))
}

// helpRows draws the key rows of the overlay: a flat list gets the close
// and quit keys last; a grouped list draws each header bold in the accent
// tone with a blank row before every group but the first.
func (m *Model) helpRows() []string {
	_, keys := m.helpKeys()
	if !grouped(keys) {
		keys = append(keys, quitKeys...)
	}
	rows := []string{}
	for i := 0; i+1 < len(keys); i += 2 {
		if keys[i+1] == "" {
			if len(rows) > 0 {
				rows = append(rows, "")
			}
			rows = append(rows, m.tint(keys[i], toneAccent, sgrBold))
			continue
		}
		name := keys[i] + strings.Repeat(" ", max(1, 18-ansi.StringWidth(keys[i])))
		rows = append(rows, paint(name, sgrBold)+paint(keys[i+1], sgrFaint))
	}
	return rows
}

// helpBody is the number of key rows the overlay can show: the height less
// the title, its blank row and the footer.
func (m *Model) helpBody() int {
	return max(1, m.height-3)
}

// helpScrollMax is the furthest the overlay scrolls: the offset at which
// its last row is on the last body row, or zero when everything fits.
func (m *Model) helpScrollMax() int {
	return max(0, len(m.helpRows())-m.helpBody()+1)
}

// helpPage is how far PgUp and PgDn move the overlay: the body less the
// two rows that say what is above and below.
func (m *Model) helpPage() int {
	return max(1, m.helpBody()-2)
}

// scrollHelp moves the overlay by a number of rows and keeps it in range.
func (m *Model) scrollHelp(rows int) {
	m.helpScroll = min(max(0, m.helpScroll+rows), m.helpScrollMax())
}

func (m *Model) helpView() []string {
	title, _ := m.helpKeys()
	rows, body := m.helpRows(), m.helpBody()
	footer := hints("?", "close", "Esc", "close", "q", "quit")
	if len(rows) > body {
		// The rows above and below the window each take its first or last
		// row to say how many they hide. A stale offset is clamped here, so
		// a resize never leaves the window empty.
		footer += "  " + hints("↑ ↓", "scroll")
		at := min(m.helpScroll, m.helpScrollMax())
		shown := body
		if at > 0 {
			shown--
		}
		if at+shown < len(rows) {
			shown--
		}
		window := []string{}
		if at > 0 {
			window = append(window, m.tint(fmt.Sprintf("… %d more above · ↑", at), toneDim))
		}
		window = append(window, rows[at:at+shown]...)
		if rest := len(rows) - at - shown; rest > 0 {
			window = append(window, m.tint(fmt.Sprintf("… %d more below · ↓", rest), toneDim))
		}
		rows = window
	}
	lines := append([]string{paint("Keys · "+title, sgrBold), ""}, rows...)
	return append(fill(lines, m.height-1), footer)
}
