package tracking

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const userFlowNamespace = "project.flow.user"

const InvalidUserFlow = "User flow configuration is invalid."

type userFlowRecord struct {
	Name       string          `json:"name"`
	Definition flow.Definition `json:"definition"`
}

func decodeUserFlow(_, _ string, raw []byte) (userFlowRecord, error) {
	var record userFlowRecord
	if json.Unmarshal(raw, &record) != nil || record.Name == "" || record.Definition.Validate() != nil {
		return userFlowRecord{}, store.ErrCorrupt
	}
	return record, nil
}

func (v FlowView) withUserFlow(record userFlowRecord) FlowView {
	if record.Name != "" {
		v.Name, v.Source, v.Definition = record.Name, "user", record.Definition
		if record.Name == "default" {
			v.Source = "default"
		}
	}
	return v
}

// ObserveUserFlow keeps a recoverable definition for a named user flow.
// The refusal and all writers inspect the same records.
func (l *Local) ObserveUserFlow(ctx context.Context, view FlowView, usable bool) (FlowView, error) {
	key := string(view.ProjectID)
	candidate := userFlowRecord{Name: view.Name, Definition: view.Definition}
	result := view
	prepare := func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		result = view
		accepted, _, err := read(db, flowNamespace, key, decodeFlowAcceptance)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, nil, err
		}
		if accepted.Manifest.Digest != "" {
			return nil, nil, nil
		}
		previous, raw, err := read(db, userFlowNamespace, key, decodeUserFlow)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, nil, err
		}
		if !usable {
			result = view.withUserFlow(previous)
			result.Problem = InvalidUserFlow
			return nil, nil, nil
		}
		if previous.Name == "" && candidate.Name == "default" && !hasExplicitStatuses(candidate.Definition) {
			return nil, nil, nil
		}
		encoded, _ := json.Marshal(candidate)
		if bytes.Equal(raw, encoded) {
			return nil, nil, nil
		}
		old := previous.Definition
		if previous.Name == "" {
			old = candidate.Definition
			old.Phases = slices.Clone(old.Phases)
			for i := range old.Phases {
				old.Phases[i].Statuses = nil
				old.Phases[i].StatusStyles = nil
				watchers := slices.Clone(old.Phases[i].Watchers)
				old.Phases[i].Watchers = slices.DeleteFunc(watchers, func(w flow.Watcher) bool {
					return slices.ContainsFunc(w.Statuses, func(status string) bool { return !flow.ValidStatus(status) })
				})
			}
		}
		problem, err := statusActivationProblem(db, view.ProjectID, old, candidate.Definition)
		if err != nil {
			return nil, nil, err
		}
		if problem != "" {
			result = view.withUserFlow(previous)
			if previous.Name == "" {
				result = view.withUserFlow(userFlowRecord{Name: candidate.Name, Definition: old})
			}
			result.Problem = problem
			return nil, nil, nil
		}
		change := store.Change{Namespace: userFlowNamespace, Key: key, Value: encoded}
		event := store.NewEvent{Namespace: userFlowNamespace, Data: encoded}
		return []store.Change{change}, []store.NewEvent{event}, nil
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
	return result, err
}

func hasExplicitStatuses(d flow.Definition) bool {
	return slices.ContainsFunc(d.Phases, func(p flow.Phase) bool { return p.Statuses != nil })
}

func statusActivationProblem(db store.RecordView, owner project.ID, old, next flow.Definition) (string, error) {
	if !hasExplicitStatuses(old) && !hasExplicitStatuses(next) {
		return "", nil
	}
	names := next.Names()
	namespace := taskNamespace(owner)
	for after := ""; ; {
		// The project key and each decoded task key are already validated.
		rows, _ := db.Scan(namespace, after, MaxPageSize)
		for _, row := range rows {
			task, err := decodeTask(namespace, row.Key, row.Value)
			if err != nil {
				return "", err
			}
			if !next.AllowsStatus(string(task.Phase), string(task.Status)) &&
				(slices.Contains(names, string(task.Phase)) || !flow.ValidStatus(string(task.Status))) {
				return fmt.Sprintf("Phase %s cannot remove status %s while task %s uses it.", task.Phase, task.Status, task.ID), nil
			}
		}
		if len(rows) < MaxPageSize {
			break
		}
		after = rows[len(rows)-1].Key
	}
	var usage *reservationUsage
	for _, phase := range old.Phases {
		for _, status := range phase.EffectiveStatuses() {
			if next.AllowsStatus(phase.Name, status) {
				continue
			}
			if usage == nil {
				head, _, err := readReservationHead(db)
				if err != nil {
					return "", err
				}
				observed, err := readReservationUsage(db, head, owner, "", time.Time{})
				if err != nil {
					return "", err
				}
				usage = &observed
			}
			if claim := usage.phases[Phase(phase.Name)].example; claim != "" {
				return fmt.Sprintf("Phase %s cannot remove status %s while claim %s is active.", phase.Name, status, claim), nil
			}
			break
		}
	}
	return "", nil
}
