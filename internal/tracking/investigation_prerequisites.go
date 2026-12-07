package tracking

import (
	json "encoding/json/v2"
	"errors"
	"strings"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const investigationPrerequisiteNamespace = "execution.investigation_prerequisites"

type investigationPrerequisiteState struct {
	InboxID   InboxID `json:"inbox_id"`
	Recovered bool    `json:"recovered"`
}

// NoticeInvestigationPrerequisite records an observed outage. An ongoing
// outage keeps its inbox identity, even after the operator resolves it.
func (l *Local) NoticeInvestigationPrerequisite(owner project.ID, reason, message, action string) error {
	return l.observePrerequisite(owner, investigationActor, reason, &InboxDraft{
		Kind: InboxIntegrationFailure, Message: message, ActionHint: action,
		Provenance: Provenance{Source: SourceUnknown, Author: investigationActor, Reference: reason},
	})
}

// ConfirmInvestigationPrerequisite records an actual successful check.
// The inbox entry and its operator resolution remain independent.
func (l *Local) ConfirmInvestigationPrerequisite(owner project.ID, reason string) error {
	return l.observePrerequisite(owner, investigationActor, reason, nil)
}

// NoticeBuildPrerequisite deduplicates a Build outage independently of investigation.
func (l *Local) NoticeBuildPrerequisite(owner project.ID, reason, message, action string) error {
	reason = "build/" + reason
	return l.observePrerequisite(owner, buildActor, reason, &InboxDraft{
		Kind: InboxIntegrationFailure, Message: message, ActionHint: action,
		Provenance: Provenance{Source: SourceUnknown, Author: buildActor, Reference: reason},
	})
}

func (l *Local) ConfirmBuildPrerequisite(owner project.ID, reason string) error {
	return l.observePrerequisite(owner, buildActor, "build/"+reason, nil)
}

func (l *Local) NoticeQABaselinePrerequisite(owner project.ID, task TaskID, reason, message, action string) error {
	reason = "qa/" + string(task) + "/" + reason
	return l.observePrerequisite(owner, qaBaselineActor, reason, &InboxDraft{
		Kind: InboxIntegrationFailure, TaskID: task, Message: message, ActionHint: action,
		Provenance: Provenance{Source: SourceUnknown, Author: qaBaselineActor, Reference: reason},
	})
}

func (l *Local) ConfirmQABaselinePrerequisite(owner project.ID, task TaskID, reason string) error {
	return l.observePrerequisite(owner, qaBaselineActor, "qa/"+string(task)+"/"+reason, nil)
}

func (l *Local) observePrerequisite(owner project.ID, actor, reason string, outage *InboxDraft) error {
	key := string(owner) + "/" + reason
	var observed eligibilityRecords
	var state investigationPrerequisiteState
	var entry InboxEntry
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		raw, err := observed.Get(investigationPrerequisiteNamespace, key)
		if err != nil || raw == nil {
			return err
		}
		if json.Unmarshal(raw, &state, json.RejectUnknownMembers(true)) != nil || !state.InboxID.Valid() {
			return store.ErrCorrupt
		}
		entry, _, err = read(&observed, inboxNamespace(owner), string(state.InboxID), decodeInboxEntry)
		if err != nil || entry.Kind != InboxIntegrationFailure || entry.TaskID != prerequisiteTask(reason) ||
			entry.Provenance != (Provenance{Source: SourceUnknown, Author: actor, Reference: reason}) {
			return store.ErrCorrupt
		}
		return nil
	})
	if err != nil {
		return err
	}
	recovered := outage == nil
	if state.InboxID == "" && recovered || state.InboxID != "" && state.Recovered == recovered {
		return nil
	}
	var changes []store.Change
	var events []store.NewEvent
	if !recovered && (state.InboxID == "" || entry.Resolution != nil) {
		at := l.now().UTC()
		if !outage.Valid() || !validInboxTime(at) {
			return ErrInvalid
		}
		state.InboxID = InboxID(newID())
		entry := InboxEntry{ID: state.InboxID, ProjectID: owner, InboxDraft: *outage, Revision: 1, CreatedAt: at, UpdatedAt: at}
		conditions, err := l.inboxSubjectConditions(owner, entry.InboxDraft)
		if err != nil {
			return err
		}
		change, event, err := inboxWrite(entry, "inbox.created")
		if err != nil {
			return err
		}
		observed.conditions = append(observed.conditions, conditions...)
		observed.conditions = append(observed.conditions, store.Condition{Namespace: change.Namespace, Key: change.Key})
		changes, events = append(changes, change), append(events, event)
	}
	state.Recovered = recovered
	data, _ := json.Marshal(state)
	changes = append(changes, store.Change{Namespace: investigationPrerequisiteNamespace, Key: key, Value: data})
	events = append(events, store.NewEvent{Namespace: investigationPrerequisiteNamespace, Data: data})
	err = l.db.WriteIf(observed.conditions, changes, events)
	if errors.Is(err, store.ErrConflict) {
		return ErrConflict
	}
	return err
}

func prerequisiteTask(reason string) TaskID {
	rest, qa := strings.CutPrefix(reason, "qa/")
	if !qa {
		return ""
	}
	task, _, _ := strings.Cut(rest, "/")
	return TaskID(task)
}
