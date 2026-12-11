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
	Autopilots     map[string]AutopilotState `json:"autopilots,omitempty"`
	ProjectID      project.ID                `json:"project_id"`
	Source         string                    `json:"source"`
	Name           string                    `json:"name"`
	Definition     flow.Definition           `json:"definition"`
	RepositoryRoot string                    `json:"repository_root,omitempty"`
	Repository     *flow.Manifest            `json:"repository,omitempty"`
	AcceptedDigest string                    `json:"accepted_digest,omitempty"`
	Paused         []string                  `json:"paused_phases,omitempty"`
	Problem        string                    `json:"problem,omitempty"`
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
	owner := view.ProjectID
	_, projectRow, err := l.readProject(owner)
	if err != nil {
		return FlowView{}, err
	}
	key := string(owner)
	current, raw, err := read(l.db, flowNamespace, key, decodeFlowAcceptance)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return FlowView{}, err
	}
	if view.AcceptedDigest != current.Manifest.Digest {
		return FlowView{}, ErrConflict
	}
	next := current
	if digest != "" {
		if view.Repository == nil || digest != view.Repository.Digest {
			return FlowView{}, ErrConflict
		}
		next = flowAcceptance{Manifest: *view.Repository}
	} else if raw != nil {
		next.Paused = make([]string, 0, len(current.Manifest.Definition.Phases))
		changed := current.Manifest.ChangedPhases(observed)
		for _, phase := range current.Manifest.Definition.Names() {
			if slices.Contains(current.Paused, phase) || slices.Contains(changed, phase) {
				next.Paused = append(next.Paused, phase)
			}
		}
	}
	if next.Manifest.Digest != current.Manifest.Digest || !slices.Equal(next.Paused, current.Paused) {
		if err := l.writeFlowAcceptance(owner, projectRow, raw, current, &next); err != nil {
			return FlowView{}, err
		}
	}
	return view.withAcceptance(next), nil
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

func (l *Local) writeFlowAcceptance(owner project.ID, projectRow, old []byte, current flowAcceptance, next *flowAcceptance) error {
	at, key := l.now().UTC(), string(owner)
	conditions := []store.Condition{
		{Namespace: projectNamespace, Key: key, Expected: projectRow},
		{Namespace: flowNamespace, Key: key, Expected: old},
	}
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
			return err
		}
		conditions = append(conditions, store.Condition{Namespace: change.Namespace, Key: change.Key})
		changes, events = append(changes, change), append(events, event)
	case len(next.Paused) == 0 && current.Notice != "":
		entry, checks, err := l.readInboxEntry(owner, current.Notice)
		if err != nil {
			return err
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
				return err
			}
			// The project precondition is already present.
			conditions = append(conditions, checks[len(checks)-1])
			changes, events = append(changes, change), append(events, event)
		}
	}
	value, valueErr := json.Marshal(next)
	event, eventErr := json.Marshal(audit)
	if valueErr != nil || eventErr != nil {
		return ErrInvalid
	}
	changes = append(changes, store.Change{Namespace: flowNamespace, Key: key, Value: value})
	events = append(events, store.NewEvent{Namespace: flowNamespace, Data: event})
	if err := l.db.WriteIf(conditions, changes, events); errors.Is(err, store.ErrConflict) {
		return ErrConflict
	} else {
		return err
	}
}

// CurrentFlow applies the last accepted declaration without consulting
// repository files. It can be used for placement while acceptance is paused.
func (l *Local) CurrentFlow(view FlowView) (FlowView, error) {
	current, _, err := l.FlowSource(view)
	return current, err
}

// FlowSource returns the effective accepted definition and its store fence.
func (l *Local) FlowSource(view FlowView) (FlowView, store.Condition, error) {
	key := string(view.ProjectID)
	record, raw, err := read(l.db, flowNamespace, key, decodeFlowAcceptance)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return FlowView{}, store.Condition{}, err
	}
	return view.withAcceptance(record), store.Condition{Namespace: flowNamespace, Key: key, Expected: raw}, nil
}

func (view FlowView) withAcceptance(record flowAcceptance) FlowView {
	if record.Manifest.Digest != "" {
		view.Source, view.Name, view.Definition = "repository", "repository", record.Manifest.Definition
		view.AcceptedDigest, view.Paused = record.Manifest.Digest, record.Paused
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
	_, projectRow, err := l.readProject(owner)
	if err != nil {
		return Task{}, err
	}
	record, raw, err := read(l.db, flowNamespace, string(owner), decodeFlowAcceptance)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return Task{}, err
	}
	view = view.withAcceptance(record)
	phase := draft.Phase
	if phase == "" {
		phase = Phase(view.Definition.Phases[0].Name)
	}
	if !slices.Contains(view.Definition.Names(), string(phase)) || !validPRURL(draft.PRURL) {
		return Task{}, ErrInvalid
	}
	initial := Task{Phase: phase, Status: StatusQueued, FlowCard: true, PRURL: draft.PRURL}
	task, event := newTaskRecord(owner, draft, initial, "task.created", l.now().UTC())
	return commit(l.db, taskNamespace(owner), string(task.ID), nil, task, event,
		store.Condition{Namespace: projectNamespace, Key: string(owner), Expected: projectRow},
		store.Condition{Namespace: flowNamespace, Key: string(owner), Expected: raw},
	)
}
