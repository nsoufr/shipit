package tracking

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const flowNamespace = "project.flow.acceptance"

type FlowView struct {
	AcceptedRepository     *flow.Manifest            `json:"-"`
	ObservationUnavailable bool                      `json:"-"`
	ExecutionPaused        bool                      `json:"execution_paused,omitempty"`
	Autopilots             map[string]AutopilotState `json:"autopilots,omitempty"`
	ProjectID              project.ID                `json:"project_id"`
	Source                 string                    `json:"source"`
	EffectiveStatuses      map[string][]string       `json:"effective_statuses,omitempty"`
	Name                   string                    `json:"name"`
	Definition             flow.Definition           `json:"definition"`
	RepositoryRoot         string                    `json:"repository_root,omitempty"`
	Repository             *flow.Manifest            `json:"repository,omitempty"`
	AcceptedDigest         string                    `json:"accepted_digest,omitempty"`
	Paused                 []string                  `json:"paused_phases,omitempty"`
	Problem                string                    `json:"problem,omitempty"`
}

// PhaseTrusted is the trust fence for a repository phase. A future
// launcher must resolve a fresh view before applying this fence.
func (v FlowView) PhaseTrusted(phase string) bool {
	return slices.Contains(v.Definition.Names(), phase) &&
		(v.Source != "repository" || !slices.Contains(v.Paused, phase))
}

type flowAcceptance struct {
	Manifest flow.Manifest `json:"manifest"`
	Paused   []string      `json:"paused_phases,omitempty"`
	Notice   InboxID       `json:"notice_id,omitempty"`
}

// ReviewFlow compares the current observation with persisted acceptance. An
// empty digest observes. A nonempty digest consents to exactly that snapshot.
func (l *Local) ReviewFlow(view FlowView, observed *flow.Manifest, digest string) (FlowView, error) {
	return l.reviewFlow(context.Background(), view, observed, digest)
}

// ReviewObservedFlow compares the observation under the write transaction
// when it would change acceptance. An unchanged read needs no writer.
func (l *Local) ReviewObservedFlow(ctx context.Context, view FlowView, observed *flow.Manifest, digest string) (FlowView, error) {
	return l.reviewFlow(ctx, view, observed, digest)
}

func (l *Local) reviewFlow(ctx context.Context, view FlowView, observed *flow.Manifest, digest string) (FlowView, error) {
	var result FlowView
	var refusal error
	key := string(view.ProjectID)
	prepare := func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		p, _, err := readProjectRecord(db, view.ProjectID)
		if err != nil {
			return nil, nil, err
		}
		current, _, err := read(db, flowNamespace, key, decodeFlowAcceptance)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, nil, err
		}
		next := current
		problem := view.Problem
		refusal = nil
		sameAcceptance := view.AcceptedDigest == current.Manifest.Digest
		candidateIsCurrent := observed != nil && observed.Digest == current.Manifest.Digest
		accept := digest != "" && view.Repository != nil && observed != nil && digest == observed.Digest && digest == view.Repository.Digest &&
			(sameAcceptance || candidateIsCurrent)
		if digest != "" && !accept {
			refusal = ErrConflict
		}
		if observed != nil && observed.Digest != current.Manifest.Digest {
			previous, _, err := read(db, userFlowNamespace, key, decodeUserFlow)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return nil, nil, err
			}
			prior := view.withUserFlow(previous).withAcceptance(current)
			blocker, err := statusActivationProblem(db, view.ProjectID, prior.Definition, observed.Definition)
			if err != nil {
				return nil, nil, err
			}
			if blocker != "" {
				problem = blocker
				if accept {
					refusal, accept = ErrConflict, false
				}
			}
		}
		switch {
		case accept:
			next = flowAcceptance{Manifest: *view.Repository}
		case sameAcceptance && current.Manifest.Digest != "":
			next.Paused = make([]string, 0, len(current.Manifest.Definition.Phases))
			changed := current.Manifest.ChangedPhases(observed)
			for _, phase := range current.Manifest.Definition.Names() {
				if slices.Contains(current.Paused, phase) || slices.Contains(changed, phase) {
					next.Paused = append(next.Paused, phase)
				}
			}
		}
		result = view.withAcceptance(next)
		result.Problem = problem
		if !sameAcceptance && !candidateIsCurrent {
			result.ObservationUnavailable = true
		}
		if next.Manifest.Digest == current.Manifest.Digest && slices.Equal(next.Paused, current.Paused) {
			return nil, nil, nil
		}
		return l.flowAcceptanceWrites(db, p, current, &next)
	}
	var changing bool
	err := l.db.ReadRecords(func(db store.RecordView) error {
		changes, _, err := prepare(db)
		changing = len(changes) != 0
		return err
	})
	if err == nil && changing {
		err = l.db.WriteFromViewContext(ctx, prepare)
	}
	if err == nil {
		err = refusal
	}
	return result, err
}

func decodeFlowAcceptance(_, _ string, raw []byte) (flowAcceptance, error) {
	var record flowAcceptance
	if jsonv2.Unmarshal(raw, &record, jsonv2.RejectUnknownMembers(true)) != nil || !record.Manifest.Valid() ||
		(len(record.Paused) != 0) != record.Notice.Valid() ||
		slices.ContainsFunc(record.Paused, func(name string) bool { return !slices.Contains(record.Manifest.Definition.Names(), name) }) {
		return flowAcceptance{}, store.ErrCorrupt
	}
	return record, nil
}

func (l *Local) flowAcceptanceWrites(db store.RecordView, p projectRecord, current flowAcceptance, next *flowAcceptance) ([]store.Change, []store.NewEvent, error) {
	owner := p.ID
	at, key := l.now().UTC(), string(owner)
	var changes []store.Change
	var events []store.NewEvent
	audit := struct {
		ProjectID      project.ID     `json:"project_id"`
		At             time.Time      `json:"at"`
		Kind           string         `json:"kind"`
		AcceptedDigest string         `json:"accepted_digest"`
		Accepted       *flow.Manifest `json:"accepted,omitempty"`
		Paused         []string       `json:"paused_phases,omitempty"`
	}{ProjectID: owner, At: at, AcceptedDigest: next.Manifest.Digest, Paused: next.Paused}
	if len(next.Paused) == 0 {
		audit.Kind, audit.Accepted = "flow.accepted", &next.Manifest
	} else {
		audit.Kind = "flow.paused"
	}
	switch {
	case len(next.Paused) != 0 && current.Notice == "":
		next.Notice = InboxID(newID())
		entry := InboxEntry{ID: next.Notice, ProjectID: owner, Revision: 1, CreatedAt: at, UpdatedAt: at,
			InboxDraft: InboxDraft{Kind: InboxIntegrationFailure, Message: "Repository flow changed and affected phases are paused.",
				ActionHint: "Review shipit flow show, then accept the new digest with shipit flow accept.",
				Provenance: Provenance{Source: SourceUnknown, Author: "shipit-flow"}},
		}
		change, event, err := inboxWrite(entry, "inbox.created")
		if err != nil {
			return nil, nil, err
		}
		changes, events = append(changes, change), append(events, event)
	case len(next.Paused) == 0 && current.Notice != "":
		entry, _, err := read(db, inboxNamespace(owner), string(current.Notice), decodeInboxEntry)
		if err != nil {
			return nil, nil, err
		}
		if entry.Resolution == nil {
			entry.Revision++
			entry.UpdatedAt = l.updatedAt(entry.UpdatedAt)
			entry.Resolution = &InboxResolution{
				InboxResolutionInput: InboxResolutionInput{Actor: "shipit-flow", Disposition: InboxAcknowledged, Note: "Repository flow accepted."},
				At:                   entry.UpdatedAt, Revision: entry.Revision,
			}
			change, event, err := inboxWrite(entry, "inbox.resolved")
			if err != nil {
				return nil, nil, err
			}
			changes, events = append(changes, change), append(events, event)
		}
	}
	value, valueErr := json.Marshal(next)
	event, eventErr := json.Marshal(audit)
	if valueErr != nil || eventErr != nil {
		return nil, nil, ErrInvalid
	}
	changes = append(changes, store.Change{Namespace: flowNamespace, Key: key, Value: value})
	events = append(events, store.NewEvent{Namespace: flowNamespace, Data: event})
	if current.Manifest.Digest == "" {
		for _, phase := range next.Manifest.Definition.Phases {
			if phase.Autopilot == nil {
				continue
			}
			state, err := readAutopilot(db, owner, phase.Name)
			if err != nil {
				return nil, nil, err
			}
			if state.Revision != 0 {
				continue
			}
			change, event := deliveryWrite(autopilotNamespace, autopilotKey(owner, phase.Name), AutopilotState{
				Enabled:  p.RepositoryAutopilotDefaults && phase.Autopilot.Default == "on",
				Revision: 1,
			})
			changes, events = append(changes, change), append(events, event)
		}
	}
	return changes, events, nil
}

// CurrentFlow applies the last accepted declaration without consulting
// repository files. It can be used for placement while acceptance is paused.
func (l *Local) CurrentFlow(view FlowView) (FlowView, error) {
	current, _, err := l.FlowSource(view)
	return current, err
}

// FlowSource returns the effective definition and the records on which it depends.
func (l *Local) FlowSource(view FlowView) (FlowView, []store.Condition, error) {
	var current FlowView
	var conditions []store.Condition
	err := l.db.ReadRecords(func(db store.RecordView) error {
		observed := eligibilityRecords{view: db}
		var err error
		current, err = readEffectiveFlow(&observed, view)
		conditions = observed.conditions
		return err
	})
	return current, conditions, err
}

func readEffectiveFlow(db recordGetter, view FlowView) (FlowView, error) {
	key := string(view.ProjectID)
	record, _, err := read(db, flowNamespace, key, decodeFlowAcceptance)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return FlowView{}, err
	}
	if record.Manifest.Digest != "" {
		return view.withAcceptance(record), nil
	}
	user, _, err := read(db, userFlowNamespace, key, decodeUserFlow)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return FlowView{}, err
	}
	return view.withUserFlow(user), nil
}

func (view FlowView) withAcceptance(record flowAcceptance) FlowView {
	if record.Manifest.Digest != "" {
		view.Source, view.Name, view.Definition = "repository", "repository", record.Manifest.Definition
		view.AcceptedDigest, view.Paused = record.Manifest.Digest, record.Paused
		view.AcceptedRepository = &record.Manifest
	}
	return view
}

// VisitAcceptedFlows walks the acceptance index in bounded pages. The
// visitor performs I/O outside the store's read transaction.
func (l *Local) VisitAcceptedFlows(ctx context.Context, visit func(project.ID)) {
	const limit = 8
	for after := ""; ctx.Err() == nil; {
		rows, err := l.db.Scan(flowNamespace, after, limit)
		if err != nil {
			return
		}
		for _, row := range rows {
			if ctx.Err() != nil {
				return
			}
			visit(project.ID(row.Key))
			after = row.Key
		}
		if len(rows) < limit {
			return
		}
	}
}

// CreateFlowTask gives a new card the ordered first phase of its project's
// effective flow. The acceptance row is fenced with the task creation.
func (l *Local) CreateFlowTask(view FlowView, draft NewTask) (Task, error) {
	owner := view.ProjectID
	if view.Definition.Validate() != nil || !validTaskDraft(TaskDraft{Title: draft.Title, Description: draft.OriginalReport, Priority: draft.Priority, Labels: draft.Labels}) {
		return Task{}, ErrInvalid
	}
	if !validPRURL(draft.PRURL) {
		return Task{}, ErrInvalid
	}
	at := l.now().UTC()
	var task Task
	err := l.db.WriteFromView(func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		if _, _, err := readProject(db, owner); err != nil {
			return nil, nil, err
		}
		current, err := readEffectiveFlow(db, view)
		if err != nil {
			return nil, nil, err
		}
		phase := draft.Phase
		if phase == "" {
			phase = Phase(current.Definition.Phases[0].Name)
		}
		if !slices.Contains(current.Definition.Names(), string(phase)) {
			return nil, nil, ErrInvalid
		}
		initial := Task{Phase: phase, Status: StatusQueued, FlowCard: true, PRURL: draft.PRURL}
		var event AuditEvent
		task, event = newTaskRecord(owner, draft, initial, "task.created", at)
		namespace, key := taskNamespace(owner), string(task.ID)
		unique := db.CheckConditions([]store.Condition{{Namespace: namespace, Key: key}})
		change, encodeErr := trackingChange(namespace, key, task)
		changes, events, err := trackingBatch([]store.Change{change}, event)
		return changes, events, errors.Join(unique, encodeErr, err)
	})
	if err != nil {
		return Task{}, cardWriteError(err)
	}
	return task, nil
}
