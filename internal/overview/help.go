package overview

import (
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
		}
		return nil
	}
	if key == "?" && !m.typing() {
		m.help = true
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

var (
	quitKeys    = []string{"?", "Show or hide keys", "q", "Quit"}
	detailPages = []string{"← →", "Scroll a line", "PgUp / PgDn", "Previous or next page of records, or scroll a page"}
	scrollKeys  = []string{"← →", "Scroll a line", "PgUp / PgDn", "Scroll a page"}
	// dispatchKeys lead the board and task keys; workflow actions under a
	// are decisions, not dispatch.
	dispatchKeys = []string{"s", "Run the phase skill in the harness", "c", "Send a custom prompt to the harness",
		"h", "Switch between Claude and Codex"}
	workflowActions = "Card moves and inbox actions"
	taskActions     = workflowActions + ". A digit in the action menu chooses an entry"
	// moveTask is g on the task tabs that offer Move card.
	moveTask = "Move the card: pick its phase and status"
	// sessionKeys act on the task's running harness sessions; without one,
	// r reloads.
	sessionKeys = []string{"1–9", "Return to a numbered running session", "x", "End a running or lost session",
		sessionhost.ReturnKeys, "In a background session: return here and leave it running"}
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
		keys := dispatchKeys
		if m.selection.phase > 0 {
			keys = slices.Concat(keys, []string{"Shift+↑ / Shift+↓", "Extend or shrink a card range", "s", "Review one phase skill for the selected range", "Esc", "Clear the selected range"})
		}
		return "Board", slices.Concat(keys, []string{"Tab / Shift-Tab", "Next or previous tab: Overview, then each phase", "↑ ↓", "Move through every card and collapsed status",
			"← →", "Jump to the previous or next status", "⏎ Enter", "Open the selected task, or expand a collapsed status",
			"Space", "Collapse or expand the selected status", "Shift+F", "Search this tab; Overview searches every phase", "i", "Open the project inbox",
			"g", "Move the selected card: pick its phase and status", "u", "Right after a move: move the card back", "Shift+R", "Run, requeue or run watchers for the selected card", "Shift+P", "Pin or unpin the selected card", "Shift+A", "Autopilot, script restart and watchers for this phase or the selected card’s phase", "m", "Expand or collapse metrics", "PgUp / PgDn", "Previous or next page",
			"Esc", "Clear the search, or choose another project", "p", "Choose another project", "r", "Refresh now"})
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
	back := []string{"r", "Reload", "Esc", "Back"}
	switch d.panel {
	case inbox:
		keys := append([]string{"↑ ↓", "Select an entry", "⏎ Enter", "Read the selected entry"}, detailPages...)
		return "Inbox", append(keys, "r", "Reload", "Esc", "Back to the board")
	case inboxEntry:
		keys := append([]string{"↑ ↓", "Select evidence, or scroll without evidence"}, scrollKeys...)
		keys = append(keys, "⏎ Enter", "Preview the selected evidence", "t", "Open the entry's task", "a", workflowActions)
		return "Inbox entry", append(keys, back...)
	case versions:
		keys := append([]string{"↑ ↓", "Select a version", "⏎ Enter", "Preview the selected version"}, detailPages...)
		return "Artifact versions", append(keys, back...)
	case preview:
		return "Artifact preview", append([]string{"↑ ↓ ← →", "Scroll a line", "PgUp / PgDn", "Scroll a page", "a", workflowActions, "g", moveTask}, back...)
	}
	keys := append([]string{"Tab / Shift-Tab", "Next or previous section", "↑ ↓", "Select a record, or scroll without records"}, detailPages...)
	switch d.panel {
	case summary:
		keys = append([]string{"Tab / Shift-Tab", "Next or previous section", "↑ ↓", "Select a section header"}, scrollKeys...)
		keys = append(keys, "Space / ⏎ Enter", "Collapse or expand the selected section", "+ / -", "Expand or collapse every section")
	case artifacts:
		keys = append(keys, "⏎ Enter", "Preview the selected version", "v", "Browse versions of the selected artifact")
	case talks:
		keys = append(keys, "⏎ / r", "Attach to the selected conversation while it runs, else review resuming it",
			"", "An autopilot conversation resumes when its run is ready, and opens nothing when released",
			"", "A daemon run row attaches while it runs, else reviews resuming its conversation")
	}
	if d.panel != artifacts {
		keys = append(keys, "v", "Open Conversations from every task tab except Artifacts")
	}
	if d.panel != talks {
		keys = append(keys, "r", "Return or reload. With +N more · r lists all, choose from every running session")
	}
	taskDispatch := slices.Clone(dispatchKeys)
	taskDispatch[1] += ". Use a digit in the skill picker"
	keys = append(slices.Concat(taskDispatch, sessionKeys, keys), "a", taskActions)
	if d.panel == summary {
		keys = append(keys, "g", moveTask)
	}
	keys = append(keys, "Shift+R", "Run, requeue or run watchers for this card")
	return detailTabs[d.panel], append(keys, "Esc", "Back")
}

func (m *Model) helpView() []string {
	title, keys := m.helpKeys()
	keys = append(keys, quitKeys...)
	lines := []string{paint("Keys · "+title, sgrBold), ""}
	for i := 0; i+1 < len(keys); i += 2 {
		name := keys[i] + strings.Repeat(" ", max(1, 18-ansi.StringWidth(keys[i])))
		lines = append(lines, paint(name, sgrBold)+paint(keys[i+1], sgrFaint))
	}
	return append(fill(lines, m.height-1), hints("?", "close", "Esc", "close", "q", "quit"))
}
