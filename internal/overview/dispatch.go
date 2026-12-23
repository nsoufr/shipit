package overview

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/conversations"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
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

// promptLimit bounds a custom prompt in bytes.
const promptLimit = 4000

// Dispatch opens a fresh harness session. An empty TaskID is a project
// session. Prompt is the complete initial prompt.
type Dispatch struct {
	ProjectID   project.ID
	ProjectName string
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
	// Token links the first transcript message to this fresh session.
	Token string
	// Phase is the task's canonical phase, whose launch settings apply.
	Phase tracking.Phase
}

// Dispatch is nonzero only after an explicit dispatch confirmation.
func (m *Model) Dispatch() Dispatch { return m.dispatch }

// SetManualHarness supplies the saved harness preference for phases that
// do not declare an autopilot.
func (m *Model) SetManualHarness(preference func(project.ID, tracking.Phase) Harness) {
	m.manualHarness = preference
}

// harnessFor is the harness chosen with h for this session, else the
// phase's configured autopilot harness, else the saved preference or Claude.
func (m *Model) harnessFor(view tracking.FlowView, phase tracking.Phase) Harness {
	if h, ok := m.harnesses[phase]; ok {
		return h
	}
	return m.phaseHarness(view, phase)
}

func (m *Model) phaseHarness(view tracking.FlowView, phase tracking.Phase) Harness {
	h := Claude
	if m.manualHarness != nil && m.manualHarness(view.ProjectID, phase) == Codex {
		h = Codex
	}
	return PhaseHarness(view, phase, h)
}

// PhaseHarness prefers the declaring phase's autopilot harness to the
// project's saved preference for that phase.
func PhaseHarness(view tracking.FlowView, phase tracking.Phase, fallback Harness) Harness {
	for _, definition := range view.Definition.Phases {
		if definition.Name == string(phase) && definition.Autopilot != nil {
			if definition.Autopilot.Harness == "codex" {
				return Codex
			}
			return Claude
		}
	}
	return fallback
}

func (m *Model) toggleHarness(view tracking.FlowView, phase tracking.Phase) {
	next := Codex
	if m.harnessFor(view, phase) == Codex {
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
// agents key, or nothing. The agent sidebar and the launch and resume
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
// agent sidebar and the launch and resume reviews show it.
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
func (m *Model) SetSkillInstalled(installed func(Harness, string) bool) {
	m.installed = installed
	m.clearSkillPreviews()
}

// ProjectSkillReader resolves the reviewed skill and whether the current
// worktree has its exact installation for the selected harness.
type ProjectSkillReader func(tracking.FlowView, tracking.Phase, Harness, string) (skills.Document, bool, error)

func (m *Model) SetProjectSkill(reader ProjectSkillReader) {
	m.projectSkill = reader
	m.clearSkillPreviews()
}

func (m *Model) clearSkillPreviews() {
	for i := range m.details {
		m.details[i].skills = skillPreview{}
	}
}

func phaseChoices(view tracking.FlowView, phase tracking.Phase) []string {
	for _, p := range view.Definition.Phases {
		if p.Name != string(phase) {
			continue
		}
		names := slices.Sorted(maps.Keys(p.Skills))
		if p.Autopilot != nil {
			if index := slices.Index(names, p.Autopilot.Skill); index > 0 {
				copy(names[1:index+1], names[:index])
				names[0] = p.Autopilot.Skill
			}
		}
		return names
	}
	return nil
}

func (d *detailState) skillGap() string {
	t := d.data.task
	if len(phaseChoices(d.flow, t.Phase)) == 0 {
		return phaseName(t.Phase) + " has no phase skill."
	}
	return ""
}

func (m *Model) phaseOffer(owner project.ID, view tracking.FlowView, phase tracking.Phase, names []string) offer {
	h := m.harnessFor(view, phase)
	switch len(names) {
	case 0:
		return m.offerFor(owner, h, "")
	case 1:
		o := m.offerFor(owner, h, names[0])
		if m.projectSkill != nil && o.blocked == "" {
			_, current, err := m.projectSkill(view, phase, h, names[0])
			o.inline = err == nil && !current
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
		inline: m.inlineSkill(h, skill)}
}

func (h Harness) other() Harness {
	if h == Codex {
		return Claude
	}
	return Codex
}

// offer previews the selected board card's dispatch.
type offer struct {
	harness Harness
	skill   string
	picker  bool
	dir     string
	blocked string
	inline  bool
}

// inlineNote explains a skill sent inline and how to install it.
func inlineNote(h Harness) string {
	return "Not installed in " + h.Name() + ", so Shipit sends its full text; run shipit skills sync to install."
}

// boardOffer previews the selected card's dispatch by its displayed
// phase. The review that follows uses the canonical task.
func (m *Model) boardOffer() (offer, bool) {
	if !m.hasData || m.card == "" {
		return offer{}, false
	}
	phase, view := m.cardPhase, m.saved.flow
	return m.phaseOffer(m.selection.owner, view, phase, phaseChoices(view, phase)), true

}

// boardDispatch opens the selected task and, once its canonical record
// loads, the requested dispatch.
func (m *Model) boardDispatch(key string) tea.Cmd {
	if key == "h" {
		if m.card != "" {
			m.toggleHarness(m.saved.flow, m.cardPhase)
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

func (m *Model) dispatchKey(d *detailState, key string) {
	t := d.data.task
	phase := d.data.task.Phase
	if key == "h" {
		m.toggleHarness(d.flow, phase)
		return
	}
	names := []string{""}
	if key == "s" {
		if gap := d.skillGap(); gap != "" {
			d.output = gap + " Press c for a custom prompt."
			return
		}
		names = phaseChoices(d.flow, t.Phase)
	}
	h := m.harnessFor(d.flow, phase)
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
			c.inputs, c.limit = []inputField{{"Prompt", "Prompt for " + h.Name() + " (Shift+Enter adds a line)"}}, promptLimit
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
	subject := fmt.Sprintf("Task %s · revision %d · %s", t.ID, t.Revision, safe(string(t.Phase)))
	profile := m.launchProfile(request.ProjectID, request.Harness, request.Phase)
	if request.TaskID == "" && t.ID == "" {
		subject = projectSessionBrief(request.ProjectID)
		profile = m.projectProfile(request.ProjectID, request.Harness, request.Phase)
		if request.Skill != "" {
			subject += " " + safe(string(request.Phase)) + " / " + safe(request.Skill)
		}
	}
	return intent{label: label, subject: subject,
		dispatch: request, task: t, note: m.harnessNote(request.Harness), profile: profile}
}

// maxPrompt bounds the initial prompt, a single argument, in bytes below
// Linux's 128 KiB limit on one argument.
const maxPrompt = 96 << 10

var errInline = errors.New("skill cannot be sent inline")

// dispatchPrompt is the initial prompt: the skill invocation, or the skill's
// full bundled text when it is sent inline, or the custom prompt, with one
// line of task context. It never starts with a dash.
func (m *Model) dispatchPrompt(request Dispatch, t tracking.Task, custom string) (string, error) {
	brief := fmt.Sprintf("Shipit task %s in project %s (%s, revision %d, session %s): %s", t.ID, request.ProjectID, safe(string(t.Phase)), t.Revision, request.Token, safe(t.Title))
	subject := "task"
	if t.ID == "" && request.TaskID == "" {
		brief, subject = projectSessionBrief(request.ProjectID), "session"
	}
	if request.Skill == "" || !request.Inline {
		return dispatchSeed(request, "", brief, custom, subject), nil
	}
	body := request.skillText
	var err error
	if request.SkillDigest == "" {
		var description string
		description, body, err = m.bundled(request.Skill)
		body = "Description: " + description + "\n\n" + body
	}
	prompt := dispatchSeed(request, body, brief, custom, subject)
	if err != nil || len(prompt) > maxPrompt {
		return "", errors.Join(errInline, err)
	}
	return prompt, nil
}

func projectSessionBrief(owner project.ID) string {
	return conversations.ProjectBrief(string(owner))
}

// ProjectPrompt seeds a CLI launch with the authenticated, size-bounded
// skill document or the already validated custom prompt.
func ProjectPrompt(request Dispatch, skill skills.Document, custom string) string {
	return dispatchSeed(request, skill.Text(), projectSessionBrief(request.ProjectID), custom, "session")
}

// ValidProjectPrompt validates CLI prompt input before adding the project
// brief. The overview shares its byte limit and collects input directly.
func ValidProjectPrompt(prompt string) bool {
	trimmed := strings.TrimSpace(prompt)
	return len(prompt) <= promptLimit && trimmed != "" && !strings.HasPrefix(trimmed, "-") && utf8.ValidString(prompt) &&
		!strings.ContainsFunc(prompt, func(r rune) bool {
			return unicode.IsControl(r) && r != '\n' && r != '\t'
		})
}

func dispatchSeed(request Dispatch, body, brief, custom, subject string) string {
	switch {
	case request.Skill == "":
		return brief + "\n\n" + custom
	case !request.Inline:
		mark := "/"
		if request.Harness == Codex {
			mark = "$"
		}
		return mark + request.Skill + " " + brief
	}
	return "Shipit sent the " + request.Skill + " skill inline because it is not installed in " + request.Harness.Name() +
		". Follow its instructions for the Shipit " + subject + " named after them.\n\n" +
		"<shipit-skill name=\"" + request.Skill + "\">\n" + body + "\n</shipit-skill>\n\n" + brief
}

// launchKey handles the reviewed dispatch: h switches the harness and
// Enter or y opens it.
func (m *Model) launchKey(d *detailState, c *confirmation, key string) tea.Cmd {
	item := c.items[c.index]
	switch key {
	case "h":
		if d.projectSession() {
			item.dispatch.Harness = item.dispatch.Harness.other()
			if item.dispatch.Skill == "" {
				m.projectHarness = item.dispatch.Harness
			}
			if !m.projectDispatchTarget(d, &item.dispatch) {
				d.confirmation = nil
				return nil
			}
		} else {
			phase := d.data.task.Phase
			m.toggleHarness(d.flow, phase)
			item.dispatch.Harness = m.harnessFor(d.flow, phase)
		}
		if !m.prepareSkill(d, &item.dispatch) {
			d.confirmation = nil
			return nil
		}
		c.items[c.index] = m.dispatchIntent(item.task, item.dispatch)
	case "enter", "y":
		request := item.dispatch
		if d.projectSession() {
			request.ProjectName = m.boardName(d)
		} else {
			request.Token = harness.NewSessionID()
		}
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
