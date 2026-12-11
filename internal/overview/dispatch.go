package overview

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/skills"
	"github.com/contribyard/shipit/internal/tracking"
)

// Harness is an interactive harness a dispatch opens in this terminal.
type Harness string

const (
	Claude Harness = "claude"
	Codex  Harness = "codex"
)

// Name is the harness name shown to people.
func (h Harness) Name() string {
	if h == Codex {
		return "Codex"
	}
	return "Claude"
}

// phaseSkill is the bundled skill of a canonical phase and the configured
// role whose harness it opens by default. Ship has neither.
type phaseSkill struct{ skill, role string }

var phaseSkills = map[tracking.Phase]phaseSkill{
	tracking.PhaseBacklog: {"shipit-investigate", "investigate"},
	tracking.PhaseShaping: {"shipit-shape", "shape"},
	tracking.PhaseBuild:   {"shipit-delegate", "build"},
	tracking.PhaseQA:      {"shipit-qa", "qa"},
}

// promptLimit bounds a custom prompt in bytes.
const promptLimit = 4000

// Dispatch is the explicit request, after review, to open a fresh harness
// session for one task. Prompt is the complete initial prompt.
type Dispatch struct {
	ProjectID   project.ID
	TaskID      tracking.TaskID
	Harness     Harness
	Skill       string
	SkillDigest string
	skillText   string
	// Inline sends the bundled skill's full text because the harness does
	// not have its current version installed.
	Inline bool
	// Dir is the working directory shown in review. The launch resolves it
	// again and refuses when it changed.
	Dir    string
	Prompt string
	// Phase is the task's canonical phase, whose launch settings apply.
	Phase tracking.Phase
}

// Dispatch is nonzero only after an explicit dispatch confirmation.
func (m *Model) Dispatch() Dispatch { return m.dispatch }

// SetRoles supplies the configured harness of each role for a project.
// Without it, every phase defaults to Claude.
func (m *Model) SetRoles(roles func(project.ID) map[string]Harness) { m.roles = roles }

// dispatchPhase is the phase whose skill and harness apply: monitoring
// cards belong to their delivered Ship task.
func dispatchPhase(phase tracking.Phase) tracking.Phase {
	if phase == tracking.PhaseTAD {
		return tracking.PhaseShip
	}
	return phase
}

// harnessFor is the harness chosen with h for this session, else the
// project's configured role harness, else Claude.
func (m *Model) harnessFor(owner project.ID, phase tracking.Phase) Harness {
	if h, ok := m.harnesses[phase]; ok {
		return h
	}
	if role := phaseSkills[phase].role; m.roles != nil && role != "" {
		if h := m.roles(owner)[role]; h == Claude || h == Codex {
			return h
		}
	}
	return Claude
}

func (m *Model) toggleHarness(owner project.ID, phase tracking.Phase) {
	next := Codex
	if m.harnessFor(owner, phase) == Codex {
		next = Claude
	}
	if m.harnesses == nil {
		m.harnesses = make(map[tracking.Phase]Harness)
	}
	m.harnesses[phase] = next
}

// SetDispatchCheck supplies a side-effect-free check of where a harness for
// a project's tasks would run and whether it can: the directory, if known,
// and why not and what to do, or nothing. Without it every dispatch is
// offered with no directory shown. The launch re-checks either way.
func (m *Model) SetDispatchCheck(check func(project.ID, Harness) (dir, blocked string)) {
	m.check = check
}

func (m *Model) dispatchTarget(owner project.ID, h Harness) (dir, blocked string) {
	if m.check == nil {
		return "", ""
	}
	dir, blocked = m.check(owner, h)
	return dir, safe(blocked)
}

// SetLaunchNote supplies a side-effect-free note on how sessions in a
// harness start differently than usual, such as a Codex that keeps its own
// agents key, or nothing. The dispatch panel and the launch and resume
// reviews show it.
func (m *Model) SetLaunchNote(note func(Harness) string) { m.launchNote = note }

func (m *Model) harnessNote(h Harness) string {
	if m.launchNote == nil {
		return ""
	}
	return safe(m.launchNote(h))
}

// SetLaunchProfile supplies a side-effect-free summary of the configured
// launch settings a project's sessions in a phase start a harness with,
// such as "opus · effort high · plan mode · +2 dirs", or nothing. The
// dispatch panel and the launch and resume reviews show it.
func (m *Model) SetLaunchProfile(profile func(project.ID, Harness, tracking.Phase) string) {
	m.profile = profile
}

// launchProfile is the panel and review line for the launch settings, such
// as "Claude · opus · plan mode", or nothing when none are configured.
func (m *Model) launchProfile(owner project.ID, h Harness, phase tracking.Phase) string {
	if m.profile == nil {
		return ""
	}
	if summary := safe(m.profile(owner, h, phase)); summary != "" {
		return h.Name() + " · " + summary
	}
	return ""
}

// SetSkillInstalled supplies a side-effect-free check of whether a harness
// has the intact current version of a phase skill in its personal skills.
// Shipit sends a skill that is not installed inline, as its full bundled
// text. Without the check every skill is assumed installed.
func (m *Model) SetSkillInstalled(installed func(Harness, string) bool) { m.installed = installed }

// ProjectSkillReader resolves the reviewed skill and whether the current
// worktree has its exact installation for the selected harness.
type ProjectSkillReader func(tracking.FlowView, tracking.Phase, Harness, string) (skills.Document, bool, error)

func (m *Model) SetProjectSkill(reader ProjectSkillReader) { m.projectSkill = reader }

func phaseChoices(view tracking.FlowView, phase tracking.Phase) []string {
	if view.ProjectID == "" {
		if skill := phaseSkills[dispatchPhase(phase)].skill; skill != "" {
			return []string{skill}
		}
		return nil
	}
	for _, p := range view.Definition.Phases {
		if p.Name != string(phase) {
			continue
		}
		names := slices.Sorted(maps.Keys(p.Skills))
		if p.Autopilot != nil {
			index := slices.Index(names, p.Autopilot.Skill)
			copy(names[1:index+1], names[:index])
			names[0] = p.Autopilot.Skill
		}
		return names
	}
	return nil
}

func (d *detailState) skillGap() string {
	t := d.data.task
	if d.flow.ProjectID == "" {
		return skillGap(t)
	}
	if d.legacySkills() && (t.Stopped || t.CompletedOutside() || t.ExternalReview) {
		return skillGap(t)
	}
	if len(phaseChoices(d.flow, t.Phase)) == 0 {
		name := safe(string(t.Phase))
		if i := slices.Index(phases, t.Phase); i >= 0 {
			name = phaseNames[i]
		}
		return name + " has no phase skill."
	}
	return ""
}

func (m *Model) phaseOffer(owner project.ID, view tracking.FlowView, phase tracking.Phase, names []string, legacy bool) offer {
	h := m.harnessFor(owner, routePhase(phase, legacy))
	switch len(names) {
	case 0:
		return m.offerFor(owner, h, "")
	case 1:
		o := m.offerFor(owner, h, names[0])
		if m.projectSkill != nil && o.blocked == "" {
			_, current, err := m.projectSkill(view, phase, h, names[0])
			o.checked, o.inline = err == nil, err == nil && !current
		}
		return o
	default:
		o := m.offerFor(owner, h, "")
		o.picker = true
		return o
	}
}

// inlineSkill reports whether a phase skill must be sent as its full text.
func (m *Model) inlineSkill(h Harness, skill string) bool {
	return skill != "" && m.installed != nil && !m.installed(h, skill)
}

// offerFor is the dispatch of a phase skill, or of none, in harness h.
func (m *Model) offerFor(owner project.ID, h Harness, skill string) offer {
	dir, blocked := m.dispatchTarget(owner, h)
	return offer{harness: h, skill: skill, dir: dir, blocked: blocked,
		checked: m.installed != nil, inline: m.inlineSkill(h, skill), launch: m.harnessNote(h)}
}

func (h Harness) other() Harness {
	if h == Codex {
		return Claude
	}
	return Codex
}

// offer is what the dispatch panel and the board's action row present: the
// harness, the phase skill or why there is none, whether the skill is
// installed or sent inline, where it runs, and why this terminal cannot
// dispatch at all.
type offer struct {
	harness Harness
	skill   string
	picker  bool
	dir     string
	note    string
	blocked string
	// launch says how the harness starts differently than usual; profile
	// is its configured launch settings.
	launch  string
	profile string
	checked bool
	inline  bool
	// sessions are the task's running sessions, newest first, as of now.
	// background says why dispatch runs in the foreground.
	sessions   []sessionhost.Session
	now        time.Time
	background string
	// conversations is how many conversations the task has.
	conversations int
	// next is the suggested next step for the task's typed state.
	next nextStep
}

// inlineNote explains a skill sent inline and how to install it.
func inlineNote(h Harness) string {
	return "Not installed in " + h.Name() + ", so Shipit sends its full text; run shipit skills sync to install."
}

// mode is how the phase skill reaches the harness, when it was checked.
func (o offer) mode() string {
	switch {
	case o.inline:
		return " (sent inline)"
	case o.checked:
		return " (installed in " + o.harness.Name() + ")"
	}
	return ""
}

// The dispatch panel is framed up to panelWidth cells; narrower or shorter
// terminals get the one-line row.
const (
	panelWidth     = 66
	panelMinWidth  = 32
	panelMinHeight = 18
)

func dispatchMark(key string, enabled bool) string {
	if !enabled {
		return paint("["+key+"]", sgrFaint)
	}
	return paint("["+key+"]", sgrBold, sgrCyan)
}

func (o offer) title() string { return "Dispatch → " + o.harness.Name() }

// row is the one-line form: a cyan bar and title, then each key.
func (o offer) row() string {
	parts := []string{paint("▌", sgrCyan) + paint(o.title(), sgrBold, sgrCyan)}
	if next := o.next.text(); next != "" {
		parts = append(parts, "Next: "+next)
	}
	if o.blocked != "" {
		parts = append(parts, paint("✕ "+o.blocked, sgrYellow))
	} else {
		if o.picker {
			parts = append(parts, dispatchMark("s", true)+" Choose a phase skill")
		} else if o.inline {
			parts = append(parts, dispatchMark("s", true)+" Run "+o.skill+" (inline)")
		} else if o.skill != "" {
			parts = append(parts, dispatchMark("s", true)+" Run "+o.skill)
		}
		parts = append(parts, dispatchMark("c", true)+" Custom prompt")
	}
	parts = append(parts, dispatchMark("h", true)+" Switch to "+o.harness.other().Name())
	if len(o.sessions) > 0 {
		parts = append(parts, dispatchMark("r", true)+" Return to "+sessionHarness(o.sessions[0]), dispatchMark("x", true)+" End")
	}
	if o.conversations > 0 {
		parts = append(parts, dispatchMark("v", true)+" "+o.conversationCount())
	}
	return strings.Join(parts, "   ")
}

func (o offer) conversationCount() string {
	if o.conversations == 1 {
		return "1 conversation"
	}
	return fmt.Sprintf("%d conversations", o.conversations)
}

// panel frames each dispatch key on its own line. When this terminal cannot
// dispatch, the reason leads and s and c are faint.
func (o offer) panel(width int) []string {
	outer := min(panelWidth, width)
	inner := outer - 4
	enabled := o.blocked == ""
	title := o.title()
	if !enabled {
		title += " · unavailable"
	}
	title = ansi.Truncate(title, outer-6, "…")
	border := func(s string) string { return paint(s, sgrCyan) }
	lines := []string{border("╭─ ") + paint(title, sgrBold, sgrCyan) + border(" "+strings.Repeat("─", outer-5-ansi.StringWidth(title))+"╮")}
	add := func(content string) {
		content = ansi.Truncate(content, inner, "…")
		lines = append(lines, border("│")+" "+content+strings.Repeat(" ", inner-ansi.StringWidth(content))+" "+border("│"))
	}
	prose := func(text string, style sgr) {
		for _, part := range balance(strings.Split(ansi.Wrap(paint(text, style), inner, ""), "\n")) {
			add(part)
		}
	}
	label := func(s string, enabled bool) string {
		if !enabled {
			return paint(s, sgrFaint)
		}
		return s
	}
	if !enabled {
		prose(o.blocked, sgrYellow)
	} else if o.dir != "" {
		prose("In "+safe(o.dir), sgrFaint)
	}
	if enabled && o.profile != "" {
		prose(o.profile, sgrFaint)
	}
	if next := o.next.text(); next != "" {
		prose("Next: "+next, sgrBold)
	}
	switch n := len(o.sessions); {
	case n == 1:
		s := o.sessions[0]
		add(dispatchMark("r", true) + "  Return to " + sessionHarness(s) + " session " + paint("(started "+age(o.now, s.Started)+")", sgrFaint))
		add(dispatchMark("x", true) + "  End session")
	case n > 1:
		s := o.sessions[0]
		add(dispatchMark("r", true) + "  Return to a session " + paint(fmt.Sprintf("(%d running, newest %s %s)", n, sessionHarness(s), age(o.now, s.Started)), sgrFaint))
		add(dispatchMark("x", true) + "  End a session")
	}
	if o.conversations > 0 {
		add(dispatchMark("v", true) + "  " + o.conversationCount() + paint(" · view and resume", sgrFaint))
	}
	if o.picker {
		add(dispatchMark("s", enabled) + "  " + label("Choose a phase skill", enabled))
	} else if o.skill != "" {
		add(dispatchMark("s", enabled) + "  " + label("Run skill  ", enabled) + paint(o.skill, sgrBold) + label(o.mode(), enabled))
		if o.inline && enabled {
			prose(inlineNote(o.harness), sgrFaint)
		}
	}
	add(dispatchMark("c", enabled) + "  " + label("Send a custom prompt", enabled))
	add(dispatchMark("h", true) + "  Switch to " + o.harness.other().Name())
	if o.note != "" {
		prose(o.note, sgrFaint)
	}
	if o.launch != "" && enabled {
		prose(o.launch, sgrFaint)
	}
	if o.background != "" {
		prose(o.background, sgrFaint)
	}
	return append(lines, border("╰"+strings.Repeat("─", outer-2)+"╯"))
}

func (m *Model) selectedDispatchCard() boardCard {
	for _, card := range m.cards() {
		if m.selected(card) {
			return card
		}
	}
	return boardCard{}
}

func usesLegacySkills(view tracking.FlowView, flowCard bool) bool {
	return view.ProjectID == "" || view.Source == "default" && !flowCard
}

func routePhase(phase tracking.Phase, legacy bool) tracking.Phase {
	if legacy {
		return dispatchPhase(phase)
	}
	return phase
}

// boardOffer previews the selected card's dispatch by its displayed
// phase. The review that follows uses the canonical task.
func (m *Model) boardOffer() (offer, bool) {
	if !m.hasData || m.card == "" {
		return offer{}, false
	}
	phase, view := m.cardPhase, m.saved.flow
	card := m.selectedDispatchCard()
	next := suggest(phase, card.Status, card.Decisions)
	legacy := usesLegacySkills(view, card.FlowCard)
	names := phaseChoices(view, phase)
	if legacy && (next.blocked != "" || next.halted || phase == tracking.PhaseTAD) {
		names = nil // legacy monitoring projections are not TAD cards
	}
	o := m.phaseOffer(m.selection.owner, view, phase, names, legacy)
	o.next = next
	return o, true
}

// boardDispatch opens the selected task and, once its canonical record
// loads, the requested dispatch.
func (m *Model) boardDispatch(key string) tea.Cmd {
	if key == "h" {
		if m.card != "" {
			legacy := usesLegacySkills(m.saved.flow, m.selectedDispatchCard().FlowCard)
			m.toggleHarness(m.selection.owner, routePhase(m.cardPhase, legacy))
		}
		return nil
	}
	if !m.hasData || m.loadErr != nil || m.card == "" {
		return nil
	}
	cmd := m.openDetail(detailLocation{owner: m.selection.owner, task: m.card})
	m.detail().pending = key
	return cmd
}

// taskLoaded reports whether the view holds a current canonical task.
func (d *detailState) taskLoaded() bool {
	return d.task != "" && !d.loading && !d.busy && d.data.err == nil
}

// detailActions is the dispatch panel pinned above the details tabs while a
// canonical task is loaded and no review is open: framed when the terminal
// has room, else one row.
func (m *Model) detailActions(d *detailState) []string {
	if !d.taskLoaded() || d.confirmation != nil {
		return nil
	}
	t := d.data.task
	next := taskNext(t)
	note := d.skillGap()
	if note == "" && d.legacySkills() {
		note = next.blocked
	}
	var names []string
	if note == "" {
		names = phaseChoices(d.flow, t.Phase)
	}
	o := m.phaseOffer(d.owner, d.flow, t.Phase, names, d.legacySkills())
	o.profile = m.launchProfile(d.owner, o.harness, t.Phase)
	o.note, o.sessions, o.now, o.background, o.conversations = note, m.sessionTarget(d), d.now(), m.sessionNote, d.conversationCount()
	o.next = next
	if m.width < panelMinWidth || m.height < panelMinHeight {
		return []string{o.row()}
	}
	return o.panel(m.width)
}

// taskNext suggests the canonical task's next step. A confirmed delivery
// leaves no decision to suggest.
func taskNext(t tracking.Task) nextStep {
	var decisions []tracking.DecisionAction
	if t.Delivery.State != tracking.DeliveryDeployed {
		decisions = tracking.AllowedDecisions(t)
	}
	return suggest(t.Phase, t.Status, decisions)
}

// skillGap explains why the canonical task has no phase skill to run.
func skillGap(t tracking.Task) string {
	phase := dispatchPhase(t.Phase)
	switch {
	case t.Stopped:
		return "Stopped tasks have no phase skill."
	case t.CompletedOutside():
		return "Tasks completed outside Shipit have no phase skill."
	case t.ExternalReview:
		return "External reviews have no phase skill."
	case phaseSkills[phase].skill == "":
		name := safe(string(phase))
		if i := slices.Index(phases, phase); i >= 0 {
			name = phaseNames[i]
		}
		return name + " has no phase skill."
	}
	return ""
}

// dispatchKey handles s, c and h on a loaded task. s and c explain at once,
// without a review, when there is no skill or this terminal cannot dispatch.
func (d *detailState) legacySkills() bool {
	return usesLegacySkills(d.flow, d.data.task.FlowCard)
}

func (d *detailState) routingPhase() tracking.Phase {
	return routePhase(d.data.task.Phase, d.legacySkills())
}

func (m *Model) dispatchKey(d *detailState, key string) {
	t := d.data.task
	phase := d.routingPhase()
	if key == "h" {
		m.toggleHarness(d.owner, phase)
		return
	}
	names := []string{""}
	if key == "s" {
		if gap := d.skillGap(); gap != "" {
			d.output = gap + " Press c for a custom prompt."
			return
		}
		if blocked := taskNext(t).blocked; d.legacySkills() && blocked != "" {
			d.output = blocked + " Press c for a custom prompt."
			return
		}
		names = phaseChoices(d.flow, t.Phase)
	}
	h := m.harnessFor(d.owner, phase)
	dir, blocked := m.dispatchTarget(d.owner, h)
	if blocked != "" {
		d.output = blocked
		return
	}
	c := &confirmation{chosen: len(names) == 1, skillPicker: len(names) > 1, background: m.sessions != nil}
	for _, skill := range names {
		request := Dispatch{ProjectID: d.owner, TaskID: t.ID, Harness: h, Skill: skill, Dir: dir, Phase: t.Phase}
		// Skill content is resolved when choosing it, not for every row of a picker.
		if c.chosen && !m.prepareSkill(d, &request) {
			return
		}
		c.items = append(c.items, m.dispatchIntent(t, request))
		if skill == "" {
			c.inputs, c.limit = []inputField{{"Prompt", "Prompt for " + h.Name() + " (Ctrl-J adds a line)"}}, promptLimit
		}
	}
	d.confirmation = c
}

func (m *Model) prepareSkill(d *detailState, request *Dispatch) bool {
	if request.Skill == "" {
		return true
	}
	if m.projectSkill == nil {
		request.Inline = m.inlineSkill(request.Harness, request.Skill)
		return true
	}
	doc, current, err := m.projectSkill(d.flow, request.Phase, request.Harness, request.Skill)
	if err != nil {
		d.output = "Cannot load the current phase skill. " + safe(err.Error())
		return false
	}
	request.Inline, request.SkillDigest, request.skillText = !current, doc.Digest(), doc.Text()
	return true
}

func (m *Model) dispatchIntent(t tracking.Task, request Dispatch) intent {
	label := "Custom prompt to " + request.Harness.Name()
	if request.Inline {
		label = "Run " + request.Skill + " in " + request.Harness.Name() + " (sent inline)"
	} else if request.Skill != "" {
		label = "Run " + request.Skill + " in " + request.Harness.Name()
	}
	return intent{label: label, subject: fmt.Sprintf("Task %s · revision %d · %s", t.ID, t.Revision, safe(string(t.Phase))),
		dispatch: request, task: t, note: m.harnessNote(request.Harness), profile: m.launchProfile(request.ProjectID, request.Harness, request.Phase)}
}

// maxPrompt bounds the initial prompt, a single argument, in bytes below
// Linux's 128 KiB limit on one argument.
const maxPrompt = 96 << 10

var errInline = errors.New("skill cannot be sent inline")

// dispatchPrompt is the initial prompt: the skill invocation, or the skill's
// full bundled text when it is sent inline, or the custom prompt, with one
// line of task context. It never starts with a dash.
func (m *Model) dispatchPrompt(request Dispatch, t tracking.Task, custom string) (string, error) {
	brief := fmt.Sprintf("Shipit task %s in project %s (%s, revision %d): %s", t.ID, request.ProjectID, safe(string(t.Phase)), t.Revision, safe(t.Title))
	switch {
	case request.Skill == "":
		return brief + "\n\n" + custom, nil
	case !request.Inline:
		mark := "/"
		if request.Harness == Codex {
			mark = "$"
		}
		return mark + request.Skill + " " + brief, nil
	}
	body := request.skillText
	var err error
	if request.SkillDigest == "" {
		var description string
		description, body, err = m.bundled(request.Skill)
		body = "Description: " + description + "\n\n" + body
	}
	prompt := "Shipit sent the " + request.Skill + " skill inline because it is not installed in " + request.Harness.Name() +
		". Follow its instructions for the Shipit task named after them.\n\n" +
		"<shipit-skill name=\"" + request.Skill + "\">\n" + body + "\n</shipit-skill>\n\n" + brief
	if err != nil || len(prompt) > maxPrompt {
		return "", errors.Join(errInline, err)
	}
	return prompt, nil
}

// launchKey handles the reviewed dispatch: h switches the harness and
// Enter or y opens it.
func (m *Model) launchKey(d *detailState, c *confirmation, key string) tea.Cmd {
	item := c.items[c.index]
	switch key {
	case "h":
		phase := d.routingPhase()
		m.toggleHarness(d.owner, phase)
		item.dispatch.Harness = m.harnessFor(d.owner, phase)
		if !m.prepareSkill(d, &item.dispatch) {
			d.confirmation = nil
			return nil
		}
		c.items[c.index] = m.dispatchIntent(item.task, item.dispatch)
	case "enter", "y":
		request := item.dispatch
		prompt, err := m.dispatchPrompt(request, item.task, strings.Join(c.values, ""))
		d.confirmation = nil
		if err != nil {
			d.output = request.Skill + " cannot be sent inline. Run shipit skills sync to install it, or press c for a custom prompt."
			return nil
		}
		request.Prompt = prompt
		m.dispatch = request
		return tea.Quit
	}
	return nil
}
