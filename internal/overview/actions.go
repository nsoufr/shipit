package overview

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/sessionhost"
	"github.com/contribyard/shipit/internal/tracking"
)

const detailTimeout = 4 * time.Second

type cardMover interface {
	MoveCard(context.Context, project.ID, tracking.TaskID, uint64, tracking.CardUpdate) (tracking.CardReceipt, error)
}

type intent struct {
	move       *tracking.CardUpdate
	label      string
	subject    string
	at         detailLocation
	revision   uint64
	decision   tracking.DecisionInput
	resolution tracking.InboxResolutionInput
	read       bool
	window     int
	schedule   string
	tad        tracking.TADDecisionInput
	session    NativeHandoff
	dispatch   Dispatch
	task       tracking.Task
	// attach returns to a running session; end ends one.
	attach sessionhost.Session
	end    sessionhost.Session
	// reopen resumes a conversation.
	reopen Reopen
	// profile is the launch settings the harness starts with.
	profile string
	// note says how the harness of a dispatch or resume starts differently
	// than usual.
	note string
}

type confirmation struct {
	items  []intent
	index  int
	scroll int
	chosen bool
	inputs []inputField
	values []string
	text   string
	output string
	// limit is the input size in bytes; zero is the 256-byte default.
	limit int
	// background is a dispatch that starts a background session.
	background  bool
	skillPicker bool
}

type actionResult struct {
	generation uint64
	err        error
	move       bool
}

func (m *Model) actions(d *detailState) *confirmation {
	c := &confirmation{}
	t := d.data.task
	base := intent{at: d.detailLocation, revision: t.Revision}
	switch d.panel {
	case inboxEntry:
		e := d.data.entry
		base.revision = e.Revision
		base.subject = fmt.Sprintf("Inbox %s · revision %d · %s", e.ID, e.Revision, safe(string(e.Kind)))
		if e.Read == nil {
			read := base
			read.label, read.read = "Acknowledge read", true
			c.items = append(c.items, read)
		}
		if e.Resolution == nil && e.Kind != tracking.InboxMissedTAD {
			for _, disposition := range []tracking.InboxDisposition{tracking.InboxAcknowledged, tracking.InboxDismissed} {
				resolve := base
				resolve.label = "Resolve · " + string(disposition)
				resolve.resolution.Disposition = disposition
				c.items = append(c.items, resolve)
			}
		}
		if e.Kind == tracking.InboxMissedTAD {
			c.output = "Use t to inspect this entry’s typed monitoring window."
		}
	case monitoring:
		view := d.data.monitoring
		schedule := view.Schedule
		if d.selectedID() != "" && view.BlockedReason == "" && len(schedule.Gaps) == 0 && schedule.Jobs[d.index].State == tracking.TADMissed &&
			(d.entry == "" || schedule.Jobs[d.index].Notice == d.entry) {
			job := schedule.Jobs[d.index]
			base.window, base.schedule = d.index+1, schedule.ID
			base.subject = fmt.Sprintf("Task %s · schedule %s · plan %d · window %d revision %d · due %s",
				t.ID, schedule.ID, schedule.PlanVersion, base.window, job.Revision, stamp(job.Due))
			for _, action := range []tracking.TADAction{tracking.TADRun, tracking.TADSkip, tracking.TADReschedule} {
				next := base
				next.label = "Missed window · " + string(action)
				next.tad = tracking.TADDecisionInput{Action: action, Revision: job.Revision}
				c.items = append(c.items, next)
			}
		}
		c.output = "Actions require a current missed window. See monitoring status and setup evidence."
	case native, talks:
		// The Conversations tab lists its native runs after the
		// conversations.
		status, run := d.data.native, d.index
		if d.panel == talks {
			run -= len(d.talkItems())
		}
		if d.selectedID() != "" && run >= 0 && (status.Last == nil || !status.Last.Held()) {
			base.label = "Open native session"
			base.session = NativeHandoff{ProjectID: d.owner, TaskID: t.ID, Revision: t.Revision, RunID: status.Candidates[run]}
			if status.Last != nil {
				base.session.Last = status.Last.AttemptID
			}
			base.subject = fmt.Sprintf("Task %s · revision %d · run %s · prior attempt %q",
				t.ID, t.Revision, base.session.RunID, base.session.Last)
			c.items = append(c.items, base)
		}
		c.output = "A verified run and available native ownership are required."
	case summary, preview:
		pr, complete := prSubject(t.PR)
		if complete {
			c.items = taskActions(d, base, pr)
			c.output = "Release requires a reviewed plan preview. QA source/recovery decisions use the QA CLI."
		} else {
			c.output = pr
		}
		if _, ok := m.interactions.(cardMover); ok {
			c.items = append(c.items, m.moveAction(d))
		}
	default:
		c.output = "Open the task summary or a specific evidence subject to choose an action."
	}
	return c
}

func (m *Model) moveAction(d *detailState) intent {
	t := d.data.task
	return intent{label: "Move card", at: d.detailLocation, revision: t.Revision, move: &tracking.CardUpdate{},
		subject: fmt.Sprintf("Task %s · revision %d · %s/%s", t.ID, t.Revision, safe(string(t.Phase)), safe(string(t.Status)))}
}

func taskActions(d *detailState, base intent, pr string) []intent {
	t := d.data.task
	var actions []intent
	makeAction := func(label string, action tracking.DecisionAction, plan tracking.PlanVersion) intent {
		next := base
		next.label = label
		next.decision = tracking.DecisionInput{Action: action, Plan: plan, PR: t.PR}
		next.subject = fmt.Sprintf("Task %s · revision %d · plan %s/%d · %s",
			t.ID, t.Revision, plan.ArtifactID, plan.Version, pr)
		return next
	}
	if d.panel == preview && d.data.artifact.Size <= previewLimit && d.releasable() {
		next := makeAction("Release reviewed plan", tracking.Release, tracking.PlanVersion{ArtifactID: d.data.artifact.ID, Version: d.data.artifact.Version})
		next.decision.Review.GraphRevision = d.data.graph.GraphRevision
		next.subject += " · graph " + next.decision.Review.GraphRevision
		actions = append(actions, next)
	}
	// The same check the daemon records with orders the remaining
	// decisions. Release needs the preview above; Retry QA stays in the CLI.
	for _, action := range tracking.AllowedDecisions(t) {
		delivered := action == tracking.Complete && t.Delivery.State == tracking.DeliveryDeployed
		if action != tracking.Release && action != tracking.RetryQA && !delivered {
			actions = append(actions, makeAction(decisionLabels[action], action, t.Plan))
		}
	}
	return actions
}

// releasable reports whether the canonical task and its verified graph let
// a reviewed plan preview offer Release. Summary uses it for its Next row.
func (d *detailState) releasable() bool {
	t := d.data.task
	return !t.Stopped && !t.ExternalReview && d.graphReady() && len(d.data.graph.ChildIDs) == 0 &&
		t.Phase == tracking.PhaseShaping && t.Status == tracking.StatusWaitingForUser
}

func (d *detailState) graphReady() bool {
	return d.data.graphErr == nil && d.data.graph.GraphRevision != ""
}

func (m *Model) keyPress(msg tea.KeyPressMsg) tea.Cmd {
	key := msg.String()
	if key == "ctrl+c" {
		return tea.Quit
	}
	if len(m.details) == 0 {
		if m.searching {
			return m.searchKey(msg)
		}
		return m.key(key)
	}
	if m.detail().inputText(msg.Text) {
		return nil
	}
	if key == "q" {
		return tea.Quit
	}
	return m.detailKey(key)
}

func (d *detailState) inputText(text string) bool {
	c := d.confirmation
	if c == nil || !c.chosen || len(c.values) >= len(c.inputs) || text == "" {
		return false
	}
	c.addText(text)
	return true
}

func (c *confirmation) addText(text string) {
	c.text = appendLimited(c.text, text, max(256, c.limit))
}

func (m *Model) confirmKey(key string) tea.Cmd {
	d := m.detail()
	c := d.confirmation
	if key == "esc" {
		d.confirmation = nil
		return nil
	}
	if len(c.items) == 0 {
		return nil
	}
	if !c.chosen {
		switch key {
		case "up", "down":
			c.index = move(c.index, len(c.items), key)
		case "enter":
			if c.skillPicker {
				item := c.items[c.index]
				if !m.prepareSkill(d, &item.dispatch) {
					d.confirmation = nil
					return nil
				}
				c.items[c.index] = m.dispatchIntent(item.task, item.dispatch)
			}
			if item := c.items[c.index]; item.attach.ID != "" {
				m.attach, d.confirmation = item.attach, nil
				return tea.Quit
			}
			c.chosen = true
			if !c.skillPicker {
				c.inputs = c.items[c.index].fields()
			}
		}
		return nil
	}
	switch key {
	case "up", "down", "pgup", "pgdown":
		step := 1
		if key == "pgup" || key == "pgdown" {
			step = max(1, m.height-5)
		}
		c.scroll = scrollBy(c.scroll, key, step)
		return nil
	}
	if len(c.values) < len(c.inputs) {
		switch key {
		case "backspace":
			_, n := utf8.DecodeLastRuneInString(c.text)
			c.text = c.text[:len(c.text)-n]
		case "ctrl+u":
			c.text = ""
		case "ctrl+j", "shift+enter", "alt+enter":
			// Only a prompt has lines.
			if c.limit > len(c.text) {
				c.text += "\n"
			}
		case "enter":
			if c.limit > 0 && strings.TrimSpace(c.text) == "" {
				c.output = "Enter a prompt to send"
				return nil
			}
			c.values, c.text = append(c.values, strings.TrimSpace(c.text)), ""
		}
		return nil
	}
	if c.items[c.index].dispatch.TaskID != "" {
		return m.launchKey(d, c, key)
	}
	if item := c.items[c.index]; item.reopen.Conversation.ID != "" {
		return m.reopenKey(d, item, key)
	}
	if key != "y" {
		return nil
	}
	req, err := c.items[c.index].withInput(c.values)
	if err != nil {
		c.output, c.values = err.Error(), nil
		return nil
	}
	d.confirmation = nil
	if req.session.RunID != "" {
		m.handoff = req.session
		return tea.Quit
	}
	if req.end.ID != "" {
		return m.endSession(req.end)
	}
	d.busy, d.output = true, "Submitting exact displayed subject…"
	generation := m.generation
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, detailTimeout)
		defer cancel()
		return actionResult{generation: generation, err: req.submit(ctx, m.interactions), move: req.move != nil}
	}
}

// inputField is one operator input: its prompt and its short review label.
type inputField struct{ label, prompt string }

func (i intent) fields() []inputField {
	if i.session.RunID != "" || i.end.ID != "" || i.reopen.Conversation.ID != "" {
		return nil
	}
	fields := []inputField{{"Actor", "Actor (audit label)"}}
	switch {
	case i.move != nil:
		return append(fields, inputField{"Phase", "Destination phase (use its name from the board)"},
			inputField{"Status", "Status (queued, running, waiting_for_user, blocked, failed, complete)"},
			inputField{"Summary", "Move summary (optional)"})
	case i.decision.Action == tracking.Release:
		return append(fields, inputField{"Commit", "Reviewed source commit (blank only for legacy unbound projects)"})
	case i.decision.Action == tracking.Complete:
		return append(fields, inputField{"Note", "Why the work is done outside Shipit (required)"},
			inputField{"Commits", "Commit references, space-separated (optional, never verified)"})
	case i.resolution.Disposition != "":
		return append(fields, inputField{"Note", "Resolution note (optional)"})
	case i.tad.Action == tracking.TADReschedule:
		return append(fields, inputField{"Time", "New time (RFC3339 with timezone)"})
	default:
		return fields
	}
}

func (i intent) withInput(values []string) (intent, error) {
	if i.session.RunID != "" || i.end.ID != "" || i.reopen.Conversation.ID != "" {
		return i, nil
	}
	actor := values[0]
	if !tracking.ValidInboxActor(actor) {
		return intent{}, errors.New("Enter a nonempty actor audit label")
	}
	switch {
	case i.move != nil:
		update := tracking.CardUpdate{Actor: actor, Phase: tracking.Phase(values[1]), Status: tracking.Status(values[2]), Summary: values[3]}
		if !update.Valid(false) {
			return intent{}, errors.New("Enter a phase name and a supported status")
		}
		i.move = &update
	case i.decision.Action != "":
		i.decision.Actor = actor
		if i.decision.Action == tracking.Release && values[1] != "" {
			i.decision.Review.SourceCommit = values[1]
			if !i.decision.Review.Valid() {
				return intent{}, errors.New("Enter the full reviewed source commit")
			}
		}
		if i.decision.Action == tracking.Complete {
			i.decision.Note = values[1]
			commits := strings.Fields(strings.ToLower(values[2]))
			if len(commits) > len(i.decision.Commits) {
				return intent{}, fmt.Errorf("Enter at most %d commit references", len(i.decision.Commits))
			}
			copy(i.decision.Commits[:], commits)
			// Check only the typed fields; the daemon checks the subject.
			typed := tracking.DecisionInput{Action: tracking.Complete, Actor: actor, Note: i.decision.Note, Commits: i.decision.Commits}
			if !typed.Valid() {
				return intent{}, errors.New("Enter a note and unique commit references of 7 to 64 hexadecimal digits")
			}
		}
	case i.resolution.Disposition != "":
		i.resolution.Actor, i.resolution.Note = actor, values[1]
	case i.read:
		i.resolution.Actor = actor
	default:
		i.tad.Actor = actor
		if i.tad.Action == tracking.TADReschedule {
			at, err := time.Parse(time.RFC3339Nano, values[1])
			if err != nil {
				return intent{}, errors.New("Enter a date and time in RFC3339 format")
			}
			i.tad.At = at.UTC()
		}
	}
	return i, nil
}

func (i intent) submit(ctx context.Context, client interactions) error {
	switch {
	case i.move != nil:
		_, err := client.(cardMover).MoveCard(ctx, i.at.owner, i.at.task, i.revision, *i.move)
		return err
	case i.decision.Action != "":
		_, err := client.RecordHumanDecision(ctx, i.at.owner, i.at.task, i.revision, i.decision)
		return err
	case i.read:
		_, err := client.AcknowledgeInboxEntry(ctx, i.at.owner, i.at.entry, i.revision, i.resolution.Actor)
		return err
	case i.resolution.Disposition != "":
		_, err := client.ResolveInboxEntry(ctx, i.at.owner, i.at.entry, i.revision, i.resolution)
		return err
	default:
		_, err := client.DecideTAD(ctx, i.at.owner, i.at.task, i.schedule, i.window, i.tad)
		return err
	}
}

func (m *Model) acceptAction(msg actionResult) tea.Cmd {
	if len(m.details) == 0 || msg.generation != m.generation || !m.detail().busy {
		return nil
	}
	d := m.detail()
	d.busy = false
	success := "Decision recorded"
	if msg.move {
		success = "Card moved"
	}
	d.output = actionOutcome(msg.err, success)
	return m.loadDetail()
}

func actionOutcome(err error, success string) string {
	switch {
	case err == nil:
		return success
	case errors.Is(err, daemon.ErrUncertainWrite), errors.Is(err, daemon.ErrNativeReply), errors.Is(err, context.DeadlineExceeded):
		return "Outcome uncertain. Inspect refreshed evidence or session status before choosing another action."
	case errors.Is(err, tracking.ErrDecisionClaim):
		return "A run holds this task. Stop it, or release an interrupted claim with shipit task decision release-claim."
	case errors.Is(err, tracking.ErrDecisionDelivered):
		return "This task's delivery is already confirmed; it cannot be marked done outside Shipit."
	case errors.Is(err, tracking.ErrDecisionChildren):
		return "A child task is not delivered or done. Finish or mark its children first."
	case errors.Is(err, tracking.ErrDecisionStopped), errors.Is(err, tracking.ErrDecisionState):
		return "The task's state no longer allows this decision. Review refreshed evidence and choose again."
	case errors.Is(err, tracking.ErrConflict), errors.Is(err, tracking.ErrNotFound):
		return "Subject changed or was removed. Review refreshed evidence and choose again."
	case errors.Is(err, tracking.ErrNativeBusy):
		return "Native ownership is held. Inspect session status before reopening."
	case errors.Is(err, daemon.ErrUnavailable):
		return "Daemon disconnected. Reconnect and review current evidence."
	default:
		return "Action denied or failed. Review current evidence and CLI status."
	}
}
