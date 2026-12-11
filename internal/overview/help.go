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

// typing reports whether the search or a confirmation is collecting text,
// where ? is input.
func (m *Model) typing() bool {
	if len(m.details) == 0 {
		return m.searching
	}
	c := m.detail().confirmation
	return c != nil && c.chosen && len(c.values) < len(c.inputs)
}

var (
	quitKeys    = []string{"?", "Show or hide keys", "q / Ctrl-C", "Quit"}
	detailPages = []string{"← →", "Scroll a line", "PgUp / PgDn", "Previous or next page of records, or scroll a page"}
	scrollKeys  = []string{"← →", "Scroll a line", "PgUp / PgDn", "Scroll a page"}
	// dispatchKeys lead the board and task keys; workflow actions under a
	// are decisions and native sessions, not dispatch.
	dispatchKeys = []string{"s", "Run the phase skill in the harness", "c", "Send a custom prompt to the harness",
		"h", "Switch between Claude and Codex"}
	workflowActions = "Card moves, inbox actions and native sessions"
	// sessionKeys act on the task's running harness sessions; without one,
	// r reloads.
	sessionKeys = []string{"r", "Return to the running session, or reload without one", "x", "End a running session",
		"v", "Show the task's harness conversations",
		sessionhost.ReturnKeys, "In a background session: return here and leave it running"}
)

func (m *Model) helpKeys() (string, []string) {
	if len(m.details) == 0 {
		if m.selection.owner == "" {
			return "Projects", []string{"↑ ↓", "Choose a project", "⏎ Enter", "Open the selected project",
				"PgUp / PgDn", "Previous or next page", "r", "Refresh now"}
		}
		return "Board", slices.Concat(dispatchKeys, []string{"Tab / Shift-Tab", "Next or previous tab: Overview, then each phase", "↑ ↓", "Move through every card and collapsed status",
			"← →", "Jump to the previous or next status", "⏎ Enter", "Open the selected task, or expand a collapsed status",
			"Space", "Collapse or expand the selected status", "Ctrl-F", "Search this tab; Overview searches every phase", "i", "Open the project inbox",
			"g", "Move the selected card", "Shift+R", "Retry the selected failed card", "Shift+A", "Toggle autopilot for this phase or the selected card’s phase", "m", "Expand or collapse metrics", "PgUp / PgDn", "Previous or next page",
			"Esc", "Clear the search, or choose another project", "p", "Choose another project", "r", "Refresh now"})
	}
	d := m.detail()
	if c := d.confirmation; c != nil {
		if !c.chosen {
			return "Workflow actions", []string{"↑ ↓", "Choose an action", "⏎ Enter", "Review the selected action", "Esc", "Cancel"}
		}
		if c.items[c.index].reopen.Conversation.ID != "" {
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
		return "Artifact preview", append([]string{"↑ ↓ ← →", "Scroll a line", "PgUp / PgDn", "Scroll a page", "a", workflowActions}, back...)
	}
	keys := append([]string{"Tab / Shift-Tab", "Next or previous section", "↑ ↓", "Select a record, or scroll without records"}, detailPages...)
	switch d.panel {
	case summary:
		keys = append([]string{"Tab / Shift-Tab", "Next or previous section", "↑ ↓", "Select a section header"}, scrollKeys...)
		keys = append(keys, "Space / ⏎ Enter", "Collapse or expand the selected section", "+ / -", "Expand or collapse every section")
	case artifacts:
		keys = append(keys, "⏎ Enter", "Preview the selected version", "v", "Browse versions of the selected artifact")
	case monitoring:
		keys = append(keys, "e", "Preview the linked QA report")
	case talks:
		keys = append(keys, "⏎ / r", "Return to the selected conversation while it runs, else review resuming it")
	}
	keys = append(slices.Concat(dispatchKeys, sessionKeys, keys), "a", workflowActions)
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
