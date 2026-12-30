package overview

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

const (
	sidebarWidth     = 44
	sidebarThreshold = 100
	sessionNumbers   = 9
)

// numberedSessions uses the same order for the sidebar and its direct keys.
func numberedSessions(sessions []sessionhost.Session, phase tracking.Phase) []sessionhost.Session {
	sessions = slices.Clone(sessions)
	slices.SortStableFunc(sessions, func(a, b sessionhost.Session) int {
		current := func(s sessionhost.Session) bool {
			return s.Labels.Phase != "" && s.Labels.Phase == string(phase)
		}
		if current(a) != current(b) {
			if current(a) {
				return -1
			}
			return 1
		}
		return b.Started.Compare(a.Started)
	})
	return sessions
}

type agentGroup struct {
	running       []string
	titles        map[int][]string
	ended         []string
	endedSessions int
	sessions      int
	runs          int
	activeRuns    int
}

func (g *agentGroup) active(brief bool) []string {
	var rows []string
	for i, row := range g.running {
		rows = append(rows, row)
		if !brief {
			rows = append(rows, g.titles[i]...)
		}
	}
	return rows
}

func countLabel(n int, singular string) string {
	if n != 1 {
		singular += "s"
	}
	return fmt.Sprintf("%d %s", n, singular)
}

func agentPhase(view tracking.FlowView, phase string) string {
	if phase == "" {
		return "phase unknown"
	}
	for _, definition := range view.Definition.Phases {
		if definition.Name == phase {
			return phaseName(tracking.Phase(phase))
		}
	}
	return safe(phase)
}

func agentHarness(name string) string {
	switch name {
	case string(Claude), string(Codex):
		return Harness(name).Name()
	case "":
		return "Harness unknown"
	default:
		return safe(name)
	}
}

func (m *Model) agentKey(key string) string {
	return m.tint("["+key+"]", toneAccent, sgrBold)
}

func (m *Model) sidebar(d *detailState, offer offer, width, height int) []string {
	phase := d.data.task.Phase
	now := d.now()
	sessions := numberedSessions(m.sessionTarget(d), phase)
	current, past := agentGroup{titles: map[int][]string{}}, agentGroup{titles: map[int][]string{}}
	group := func(recorded string) *agentGroup {
		if recorded != "" && recorded == string(phase) {
			return &current
		}
		return &past
	}
	titleLines := func(title string) []string {
		if title == "" {
			return nil
		}
		parts := strings.Split(ansi.Wrap(title, max(1, width-2), ""), "\n")
		rows := []string{"  " + m.tint(parts[0], toneDim)}
		if len(parts) > 1 {
			rows = append(rows, "  "+m.tint(ansi.Truncate(strings.Join(parts[1:], " "), max(1, width-2), "…"), toneDim))
		}
		return rows
	}
	for i, session := range sessions {
		g := group(session.Labels.Phase)
		g.sessions++
		if i >= sessionNumbers {
			continue
		}
		status := "running"
		if g == &past {
			status = agentPhase(d.flow, session.Labels.Phase)
		}
		line := sessionHarness(session) + " · " + status + " · started " + agentAge(now, session.Started)
		if g == &past {
			line = m.tint(line, toneDim)
		}
		g.titles[len(g.running)] = titleLines(m.runningTitle(d, session))
		g.running = append(g.running, m.agentKey(strconv.Itoa(i+1))+" "+m.tint("●", toneSuccess)+" "+line)
	}
	lost := m.lostSessions(d)
	for _, session := range lost {
		g := group(session.Labels.Phase)
		g.sessions++
		g.running = append(g.running, m.tint("?", toneWarning)+" "+sessionHarness(session)+" · session lost · started "+agentAge(now, session.Started))
	}
	for _, c := range d.talkItems() {
		// A live conversation is its session's row and an autopilot
		// conversation is its daemon run's row.
		if _, live := m.liveSession(d, c); live || c.Run != "" {
			continue
		}
		g := group(c.Phase)
		g.sessions++
		g.endedSessions++
		line := "○ " + agentHarness(c.Harness)
		if g == &past {
			line += " · " + agentPhase(d.flow, c.Phase)
		}
		line += " · ended " + agentAge(now, c.Updated)
		g.ended = append(g.ended, m.tint(line, toneDim))
		g.ended = append(g.ended, titleLines(conversationTitle(c))...)
	}
	status := d.data.runs
	for _, id := range d.talkRunIDs(status.RunsByStart()) {
		run := status.CandidateDetails[id]
		g := group(string(run.Phase))
		g.runs++
		phase := ""
		if g == &past {
			phase = " · " + agentPhase(d.flow, string(run.Phase))
		}
		rows := m.runRows(run, phase, now, width)
		if run.State == tracking.DaemonRunRunning {
			g.activeRuns++
			g.running = append(g.running, rows...)
		} else {
			g.ended = append(g.ended, rows...)
		}
	}

	top := []string{paint("Agents", sgrBold) + m.tint(" · "+m.runningCount(d), toneDim)}
	if offer.dir != "" {
		// The directory is one row, truncated from the left at a "/".
		top = append(top, m.tint("In "+pathTail(safe(offer.dir), max(1, width-3)), toneDim))
	}
	metadata := []string{m.launchProfile(d.owner, offer.harness, phase)}
	if offer.blocked == "" {
		metadata = append(metadata, m.harnessNote(offer.harness), m.sessionNote)
	}
	for _, line := range metadata {
		if line != "" {
			for _, part := range strings.Split(ansi.Wrap(line, width, ""), "\n") {
				top = append(top, m.tint(part, toneDim))
			}
		}
	}

	rule := m.tint(strings.Repeat("─", width), toneRule)
	conversations, conversationsKnown := m.conversationTotal(d)
	runs, runsKnown := d.runTotal()
	if d.panel != artifacts && d.panel != talks {
		conversations = m.agentKey("v") + "  " + conversations
	}
	totals := []string{conversations, runs}
	if joined := strings.Join(totals, ", "); ansi.StringWidth(joined) <= width {
		totals = []string{joined}
	}
	bottom := append([]string{rule}, totals...)
	if len(sessions)+len(lost) > 0 {
		bottom = append(bottom, m.agentKey("x")+"  End a session")
	}
	more := ""
	if extra := len(sessions) - sessionNumbers; extra > 0 {
		more = fmt.Sprintf("+%d more", extra)
		if d.panel != talks {
			more += " · r lists all"
		}
		bottom = append([]string{more}, bottom...)
	}
	assemble := func(foldPast, foldCurrent, brief bool) []string {
		rows := slices.Clone(top)
		heading := paint("Current phase", sgrBold) + m.tint(" · "+phaseName(phase), toneDim)
		currentCount := current.sessions + current.runs
		if currentCount == 0 && conversationsKnown && runsKnown {
			rows = append(rows, heading)
			hint := "None yet"
			if offer.blocked == "" {
				key := "c"
				if len(phaseChoices(d.flow, phase)) != 0 {
					key = "s"
				}
				hint += " · " + key + " starts one"
			}
			rows = append(rows, m.tint(hint, toneDim))
		} else {
			counts := "Agent counts incomplete"
			if conversationsKnown && runsKnown {
				counts = countLabel(current.sessions, "session") + ", " + countLabel(current.runs, "run")
			}
			counts = m.tint(counts, toneDim)
			if ansi.StringWidth(heading)+3+ansi.StringWidth(counts) <= width {
				rows = append(rows, heading+" · "+counts)
			} else {
				rows = append(rows, heading, counts)
			}
			rows = append(rows, current.active(brief)...)
			if foldCurrent && len(current.ended) != 0 {
				folded := "▸ " + countLabel(current.endedSessions, "ended session") + ", " + countLabel(current.runs-current.activeRuns, "run")
				if !conversationsKnown || !runsKnown {
					folded += " listed"
				}
				rows = append(rows, m.tint(folded, toneDim))
			} else {
				rows = append(rows, current.ended...)
			}
		}
		if count := past.sessions + past.runs; count > 0 {
			title := fmt.Sprintf("Past phases · %d", count)
			if !conversationsKnown || !runsKnown {
				title += "+"
			}
			rows = append(rows, rule)
			if foldPast {
				title = "▸ " + title
			}
			rows = append(rows, paint(title, sgrBold))
			rows = append(rows, past.active(brief)...)
			if !foldPast {
				rows = append(rows, past.ended...)
			}
		}
		return append(rows, bottom...)
	}
	rows := assemble(false, false, false)
	if len(rows) > height {
		rows = assemble(true, false, false)
	}
	if len(rows) > height {
		rows = assemble(true, true, false)
	}
	if len(rows) > height {
		rows = assemble(true, true, true)
	}
	if len(rows) > height {
		// Keep the numbered sessions ahead of sidebar metadata on short screens.
		rows = append(current.active(true), past.active(true)...)
		room := height
		if more != "" {
			room--
		}
		if len(rows) > room {
			rows = m.compactSessions(sessions, now, width, room)
		}
		if len(rows) > room && len(sessions) > 0 {
			keys := m.agentKey(fmt.Sprintf("1–%d", min(len(sessions), sessionNumbers)))
			if more == "" {
				return []string{keys + " running sessions"}
			}
			if height < 2 {
				return []string{keys + " " + more}
			}
			rows = []string{keys + " running sessions"}
		}
		if more != "" {
			rows = append(rows, more)
		}
		if len(rows) < height {
			rows = append(top[:1:1], rows...)
		}
		if len(rows)+len(totals) <= height {
			rows = append(rows, totals...)
		}
	}
	return rows
}

// runningCount says how many sessions and daemon runs of the task run now.
func (m *Model) runningCount(d *detailState) string {
	active := len(m.sessionTarget(d))
	status := d.data.runs
	for _, id := range d.talkRunIDs(status.RunsByStart()) {
		if status.CandidateDetails[id].State == tracking.DaemonRunRunning {
			active++
		}
	}
	if active == 0 {
		return "none running"
	}
	return fmt.Sprintf("%d running", active)
}

// collapsedSidebar is the one-line sidebar of a narrow terminal: the count
// of running agents, the directory a dispatch would use, truncated from the
// left to the room that is left, and the key that expands it.
func (m *Model) collapsedSidebar(d *detailState, offer offer, width int) string {
	line, hint := "Agents · "+m.runningCount(d), " · A expands"
	if room := width - ansi.StringWidth(line+hint) - 3; offer.dir != "" && room >= 4 {
		line += " · " + pathTail(safe(offer.dir), room)
	}
	return m.tint(line+hint, toneDim)
}

// pathTail fits a directory into width by dropping its leading segments at
// a "/" boundary, as …/tail. A last segment wider than that loses its left.
func pathTail(dir string, width int) string {
	switch {
	case width <= 0:
		return ""
	case ansi.StringWidth(dir) <= width:
		return dir
	}
	for rest := dir; ; {
		slash := strings.Index(rest, "/")
		if slash < 0 {
			return "…" + ansi.TruncateLeft(rest, ansi.StringWidth(rest)-width+1, "")
		}
		rest = rest[slash+1:]
		if ansi.StringWidth(rest)+2 <= width {
			return "…/" + rest
		}
	}
}

func (m *Model) conversationTotal(d *detailState) (string, bool) {
	switch {
	case m.finder == nil:
		return "Conversations unavailable", false
	case d.talks == nil:
		return "Reading conversations…", false
	case d.talks.partial():
		return fmt.Sprintf("%d+ conversations", len(d.talks.items)), false
	case d.talks.err != nil:
		return "Conversations unavailable", false
	default:
		return countLabel(len(d.talks.items), "conversation"), true
	}
}

func (d *detailState) runTotal() (string, bool) {
	if d.data.runsErr != nil {
		return "Daemon runs unavailable", false
	}
	status := d.data.runs
	runs := len(status.Candidates) + len(status.Released) + len(status.History)
	if status.MoreCandidates || status.MoreReleased || status.MoreHistory {
		return fmt.Sprintf("%d+ daemon runs", runs), false
	}
	return countLabel(runs, "daemon run"), true
}

func (m *Model) compactSessions(sessions []sessionhost.Session, now time.Time, width, height int) []string {
	pack := func(showAge bool) []string {
		var rows []string
		line := ""
		for i, session := range sessions[:min(len(sessions), sessionNumbers)] {
			entry := m.agentKey(strconv.Itoa(i+1)) + " " + m.tint("●", toneSuccess) + " " + sessionHarness(session)
			if showAge {
				entry += " " + strings.TrimSuffix(agentAge(now, session.Started), " ago")
			}
			if line == "" {
				line = entry
			} else if ansi.StringWidth(line)+2+ansi.StringWidth(entry) <= width {
				line += "  " + entry
			} else {
				rows = append(rows, line)
				line = entry
			}
		}
		return append(rows, line)
	}
	rows := pack(true)
	if len(rows) > height {
		rows = pack(false)
	}
	return rows
}

func agentAge(now, at time.Time) string {
	if at.IsZero() {
		return "time unknown"
	}
	return age(now, at)
}

func (m *Model) runningTitle(d *detailState, session sessionhost.Session) string {
	for _, c := range d.talkItems() {
		if matchesConversation(session, c) {
			return conversationTitle(c)
		}
	}
	return ""
}

// keyDigit handles a single overlaid shortcut without treating text or
// modifier keys as digits.
func keyDigit(key string) int {
	if len(key) == 1 && key[0] >= '1' && key[0] <= '9' {
		return int(key[0] - '0')
	}
	return 0
}

func ordinalKey(key string, index int) string {
	if index == 0 {
		return key
	}
	return key + strconv.Itoa(index+1)
}

func (m *Model) detailFooter(d *detailState, o offer) []string {
	toggle := m.keyBlock("h")
	for _, h := range []Harness{Claude, Codex} {
		name := m.tint(h.Name(), toneDim)
		if h == o.harness {
			name = m.onBand(h.Name(), sgrBold)
		}
		toggle += " " + name
	}
	if m.width < footerLabelWidth+ansi.StringWidth(toggle)+7 {
		toggle = m.keyBlock("h") + " " + m.onBand(o.harness.Name(), sgrBold)
	}
	skills := m.skillsFooter(d, o, toggle)
	rows := []string{m.tint(strings.Repeat("─", m.width), toneRule), skills}
	if offered := m.actions(d).items; len(offered) != 0 {
		rows = append(rows, m.workflowFooter(offered))
	}
	var hints []keyHint
	if n := len(m.sessionTarget(d)); n > 0 {
		digits := make([]string, min(n, sessionNumbers))
		for i := range digits {
			digits[i] = strconv.Itoa(i + 1)
		}
		hints = append(hints, keyHint{strings.Join(digits, " "), "session"}, keyHint{"x", "end"})
		if n <= sessionNumbers && d.panel != talks {
			hints = append(hints, keyHint{"r", "return"})
		}
	} else if len(m.lostSessions(d)) > 0 {
		hints = append(hints, keyHint{"x", "end"})
	}
	switch d.panel {
	case versions:
		hints = append(hints, keyHint{"↑↓", "select"}, keyHint{"⏎", "preview"})
	case preview:
		hints = append(hints, keyHint{"↑↓", "scroll"})
	case artifacts:
		hints = append(hints, keyHint{"⏎", "preview"}, keyHint{"v", "versions"})
	case talks:
		hints = append(hints, m.talkHint(d)...)
	case summary:
		hints = append(hints, keyHint{"↑↓", "section"}, keyHint{"space", "fold"})
	}
	hints = append(hints, keyHint{"?", "keys"})
	if d.panel <= talks {
		hints = append(hints, keyHint{"Tab", "tabs"})
	}
	hints = append(hints, keyHint{"esc", "back"})
	return append(rows, m.footerRow("Keys", detailHints(hints...), ""))
}

type skillPreview struct {
	key    skillPreviewKey
	names  []string
	inline map[string]bool
}

type skillPreviewKey struct {
	phase                           tracking.Phase
	harness                         Harness
	dir, source, sourceRoot, digest string
	trusted                         bool
}

func (m *Model) skillPreviews(d *detailState, o offer, names []string) map[string]bool {
	view, phase := d.flow, d.data.task.Phase
	key := skillPreviewKey{phase: phase, harness: o.harness, dir: o.dir, source: view.Source,
		sourceRoot: view.RepositoryRoot, digest: view.AcceptedDigest, trusted: view.PhaseTrusted(string(phase))}
	if key != d.skills.key || !slices.Equal(names, d.skills.names) {
		inline := make(map[string]bool, len(names))
		for _, name := range names {
			if m.projectSkill == nil {
				inline[name] = m.inlineSkill(o.harness, name)
			} else {
				_, installed, err := m.projectSkill(view, phase, o.harness, name)
				inline[name] = err == nil && !installed
			}
		}
		d.skills = skillPreview{key: key, names: slices.Clone(names), inline: inline}
	}
	return d.skills.inline
}

func (m *Model) skillsFooter(d *detailState, o offer, toggle string) string {
	if o.blocked != "" {
		d.skills = skillPreview{}
		return m.footerRow("Skills", m.tint("✕ "+o.blocked, toneWarning), toggle)
	}
	prompt := m.keyBlock("c") + " custom prompt"
	phase := d.data.task.Phase
	names := phaseChoices(d.flow, phase)
	var skills []string
	if len(names) == 0 {
		gap := m.tint(d.skillGap(), toneDim)
		room := m.width - footerLabelWidth - ansi.StringWidth(toggle) - 2 - ansi.StringWidth(prompt) - 2
		if room > 0 {
			skills = append(skills, ansi.Truncate(gap, room, "…"))
		}
	}
	defaultSkill := ""
	for _, p := range d.flow.Definition.Phases {
		if p.Name == string(phase) && p.Autopilot != nil {
			defaultSkill = p.Autopilot.Skill
			break
		}
	}
	inline := m.skillPreviews(d, o, names)
	for i, name := range names {
		part := paint(safe(name), sgrBold)
		if i < sessionNumbers {
			part = m.keyBlock(ordinalKey("s", i)) + " " + part
		}
		if name == defaultSkill {
			part += m.tint(" · default", toneDim)
		}
		if inline[name] {
			part += m.tint(" · sent inline", toneDim)
		}
		skills = append(skills, part)
	}
	room := m.width - footerLabelWidth - ansi.StringWidth(toggle) - 2
	if len(names) != 0 {
		for shown := len(skills); shown >= 0; shown-- {
			parts := slices.Clone(skills[:shown])
			if hidden := len(names) - shown; hidden > 0 {
				more := m.tint(fmt.Sprintf("+%d more", hidden), toneDim)
				if shown == 0 {
					more = m.keyBlock("s") + " " + more
				}
				parts = append(parts, more)
			}
			content := strings.Join(append(parts, prompt), "  ")
			if ansi.StringWidth(content) <= room {
				return m.footerRow("Skills", content, toggle)
			}
		}
		skills = nil
	}
	if ansi.StringWidth(prompt) > room {
		prompt = m.keyBlock("c")
	}
	return m.footerRow("Skills", strings.Join(append(skills, prompt), "  "), toggle)
}

func (m *Model) workflowKey(key string) string {
	return m.tint("["+key+"]", toneDim, sgrBold)
}

func (m *Model) workflowFooter(items []intent) string {
	note := m.tint("each asks to confirm", toneDim)
	if slices.ContainsFunc(items, func(item intent) bool { return item.move }) {
		note = m.tint("g moves too · the others ask to confirm", toneDim)
	}
	more := m.workflowKey("a") + " More workflow actions"
	keys := make([]string, len(items))
	for i, item := range items {
		label := item.label
		if item.end.ID != "" {
			label = m.tint(label, toneFailure)
		}
		keys[i] = m.workflowKey(ordinalKey("a", i)) + " " + label
	}
	joined := strings.Join(keys, "  ")
	// The note yields before the first action folds under More.
	room := m.width - footerLabelWidth - ansi.StringWidth(note) - 2
	if ansi.StringWidth(joined) > room && ansi.StringWidth(keys[0]+"  "+more) > room {
		note, room = "", m.width-footerLabelWidth
	}
	if ansi.StringWidth(joined) > room {
		for len(keys) > 0 && ansi.StringWidth(strings.Join(keys, "  ")+"  "+more) > room {
			keys = keys[:len(keys)-1]
		}
		joined = strings.Join(append(keys, more), "  ")
	}
	return m.footerRow("Actions", joined, note)
}

const footerLabelWidth = 9

func (m *Model) footerRow(label, content, right string) string {
	prefix := m.tint(fmt.Sprintf("%-*s", footerLabelWidth, label), toneDim)
	gap := 0
	if right != "" {
		gap = 2
	}
	available := max(0, m.width-ansi.StringWidth(prefix)-ansi.StringWidth(right)-gap)
	content = ansi.Truncate(content, available, "…")
	if right != "" {
		content += strings.Repeat(" ", available-ansi.StringWidth(content)+gap) + right
	}
	return prefix + content
}

// runRows is a daemon run's sidebar row: its outcome marker, harness,
// phase when past, run number, manual mark, outcome and age; on wide
// terminals its reason follows on a dim row. A run without outcome
// members keeps the plain daemon run row.
func (m *Model) runRows(run tracking.RunDetails, phase string, now time.Time, width int) []string {
	wide := m.width >= sidebarThreshold
	text := agentHarness(run.Adapter) + phase
	if run.Attempt > 0 {
		count := fmt.Sprintf("%d/%d", run.Attempt, run.Limit)
		if wide {
			count = "run " + count
		}
		text += " · " + count
	}
	if run.Manual {
		text += " · manual"
	}
	marker, word, outcome := "◇", "daemon run", toneDim
	switch run.Outcome {
	case tracking.RunFailed:
		marker, word, outcome = "✕", "failed", toneFailure
	case tracking.RunTimedOut:
		marker, word, outcome = "✕", "timed out", toneFailure
	case tracking.RunReported:
		marker, word, outcome = "✓", "reported", toneSuccess
	}
	if run.State == tracking.DaemonRunRunning {
		marker, word, outcome = "●", run.State.Label(), toneSuccess
	} else if run.State == tracking.DaemonRunUncertain {
		word = run.State.Label()
	}
	age := agentAge(now, run.StartedAt)
	if wide || run.Outcome == "" {
		text += " · " + word + " · " + age
	} else {
		text += " · " + strings.TrimSuffix(age, " ago")
	}
	rows := []string{m.tint(marker+" "+text, toneDim)}
	if run.Outcome != "" || run.State == tracking.DaemonRunRunning {
		rows[0] = m.tint(marker, outcome) + " " + m.tint(text, toneDim)
	}
	if wide && run.Reason != "" {
		rows = append(rows, "  "+m.tint(ansi.Truncate(safe(run.Reason), max(1, width-2), "…"), toneDim))
	}
	return rows
}
