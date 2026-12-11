package tracking

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const autopilotNamespace = "execution.autopilot"

type AutopilotState struct {
	Enabled  bool   `json:"enabled"`
	Revision uint64 `json:"revision"`
}

func (v FlowView) AutopilotLabel(phase Phase) string {
	state, ok := v.Autopilots[string(phase)]
	switch {
	case !ok:
		return ""
	case !v.PhaseTrusted(string(phase)) || v.Source == "user" && v.Problem != "":
		return "paused"
	case state.Enabled:
		return "on"
	default:
		return "off"
	}
}

func (v FlowView) autopilotPhase(name string) (flow.Phase, bool) {
	for _, p := range v.Definition.Phases {
		if p.Name == name && p.Autopilot != nil {
			return p, true
		}
	}
	return flow.Phase{}, false
}

func autopilotKey(owner project.ID, phase string) string { return string(owner) + "/" + phase }

func readAutopilot(db recordGetter, owner project.ID, phase string) (AutopilotState, error) {
	raw, err := db.Get(autopilotNamespace, autopilotKey(owner, phase))
	if raw == nil || err != nil {
		return AutopilotState{}, err
	}
	var state AutopilotState
	if json.Unmarshal(raw, &state) != nil || state.Revision == 0 {
		return AutopilotState{}, store.ErrCorrupt
	}
	return state, nil
}

// ObserveAutopilots records each phase's initial setting once. A project row
// created before this feature lacks the marker and always initializes off.
func (l *Local) ObserveAutopilots(ctx context.Context, v FlowView, phase string, revision uint64) (FlowView, error) {
	if phase != "" {
		if _, ok := v.autopilotPhase(phase); !ok {
			return FlowView{}, ErrInvalid
		}
	}
	if !slices.ContainsFunc(v.Definition.Phases, func(p flow.Phase) bool { return p.Autopilot != nil }) {
		return v, nil
	}
	v.Autopilots = make(map[string]AutopilotState)
	err := l.db.WriteFromViewContext(ctx, func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		p, _, err := read(db, projectNamespace, string(v.ProjectID), decodeProjectRecord)
		if err != nil {
			return nil, nil, err
		}
		if err := checkFlowDigest(db, v.ProjectID, v.AcceptedDigest, ""); err != nil {
			return nil, nil, err
		}
		var changes []store.Change
		var events []store.NewEvent
		for _, declared := range v.Definition.Phases {
			if declared.Autopilot == nil {
				continue
			}
			state, err := readAutopilot(db, v.ProjectID, declared.Name)
			if err != nil {
				return nil, nil, err
			}
			previous := state
			if state.Revision == 0 {
				state = AutopilotState{Enabled: p.AutopilotDefaults && declared.Autopilot.Default == "on", Revision: 1}
			}
			if phase == declared.Name {
				if previous.Revision != revision || revision == math.MaxUint64 {
					return nil, nil, ErrConflict
				}
				state = AutopilotState{Enabled: !state.Enabled, Revision: state.Revision + 1}
			}
			v.Autopilots[declared.Name] = state
			if previous != state {
				change, event := deliveryWrite(autopilotNamespace, autopilotKey(v.ProjectID, declared.Name), state)
				changes, events = append(changes, change), append(events, event)
			}
		}
		return changes, events, nil
	})
	return v, err
}

func checkFlowDigest(db recordGetter, owner project.ID, digest, trustedPhase string) error {
	record, _, err := read(db, flowNamespace, string(owner), decodeFlowAcceptance)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if record.Manifest.Digest != digest || trustedPhase != "" && slices.Contains(record.Paused, trustedPhase) {
		return ErrConflict
	}
	return nil
}

func effectiveLegacyFlow(db recordGetter, cfg flow.Definition, owner project.ID) (flow.Definition, error) {
	record, _, err := read(db, flowNamespace, string(owner), decodeFlowAcceptance)
	switch {
	case err == nil:
		cfg = record.Manifest.Definition
	case !errors.Is(err, ErrNotFound):
		return flow.Definition{}, err
	}
	return cfg, nil
}

func legacyPhaseReplaced(db recordGetter, cfg flow.Definition, owner project.ID, phase Phase) (bool, error) {
	definition, err := effectiveLegacyFlow(db, cfg, owner)
	_, replaced := (FlowView{Definition: definition}).autopilotPhase(string(phase))
	return replaced, err
}

type autopilotClaim struct {
	Phase    Phase  `json:"phase"`
	Skill    string `json:"skill"`
	Harness  string `json:"harness"`
	Digest   string `json:"digest,omitempty"`
	Done     Phase  `json:"done"`
	Revision uint64 `json:"revision"`
}

func (a autopilotClaim) valid() bool {
	return flow.ValidName(string(a.Done)) && flow.ValidName(string(a.Phase)) && flow.ValidName(a.Skill) &&
		(a.Harness == "codex" || a.Harness == "claude-code") &&
		(a.Digest == "" || flow.ValidDigest(a.Digest)) && a.Revision > 0
}

func checkAutopilot(db recordGetter, owner project.ID, a autopilotClaim) error {
	if err := checkFlowDigest(db, owner, a.Digest, string(a.Phase)); err != nil {
		return err
	}
	state, err := readAutopilot(db, owner, string(a.Phase))
	if err != nil {
		return err
	}
	if !state.Enabled || state.Revision != a.Revision {
		return ErrConflict
	}
	return nil
}

// SelectAutopilot uses the same claim head and task index as the legacy
// scheduler. The phase slot follows the claim even after a card moves.
func (l *Local) SelectAutopilot(v FlowView, name string) (Reservation, Task, error) {
	return l.selectAutopilot(v, name, nil)
}

// ReserveScriptRun admits an explicit invocation of a scripted phase. An empty
// task ID reserves a phase slot without creating a card.
func (l *Local) ReserveScriptRun(v FlowView, name string, task TaskID) (Reservation, Task, error) {
	return l.selectAutopilot(v, name, &task)
}

func (l *Local) selectAutopilot(v FlowView, name string, requested *TaskID) (Reservation, Task, error) {
	phase, declared := v.autopilotPhase(name)
	if !declared || v.AutopilotLabel(Phase(name)) != "on" || requested != nil && phase.Autopilot.Script == "" {
		return Reservation{}, Task{}, ErrConflict
	}
	limit := 1
	if phase.Autopilot.Concurrency != nil {
		limit = *phase.Autopilot.Concurrency
	}
	owner := v.ProjectID
	a := autopilotClaim{Phase(phase.Name), phase.Autopilot.Skill, phase.Autopilot.Harness, v.AcceptedDigest, Phase(v.Definition.Done), v.Autopilots[phase.Name].Revision}
	var admission reservationAdmission
	err := l.db.ReadRecords(func(db store.RecordView) error {
		control, conditions, err := readProjectExecution(db, owner)
		if err != nil {
			return err
		}
		if control.State != ExecutionEnabled {
			if requested != nil {
				return ErrConflict
			}
			return nil
		}
		observed := eligibilityRecords{view: db, conditions: conditions}
		if err := checkAutopilot(&observed, owner, a); err != nil {
			return err
		}
		head, raw, err := readReservationHead(db)
		if err != nil {
			return err
		}
		if head.Generation == math.MaxUint64 {
			return ErrConflict
		}
		var firstEnabledAt time.Time
		if control.Revision == 1 {
			firstEnabledAt = control.UpdatedAt
		}
		usage, err := readReservationUsage(db, head, owner, "", firstEnabledAt)
		if err != nil {
			return err
		}
		if usage.phases[a.Phase] >= limit {
			return ErrReservationCapacity
		}
		admission = reservationAdmission{head: head, priorHead: raw, controlTime: control.UpdatedAt,
			conditions: observed.conditions, autopilot: a}
		if requested != nil && *requested == "" {
			admission.task = Task{ProjectID: owner, Phase: a.Phase, Status: StatusQueued}
			return nil
		}
		graph, _, err := readTaskGraph(&observed, owner)
		if err != nil {
			return err
		}
		_, _, delivering, err := probeCapacity(&observed, owner)
		if err != nil {
			return err
		}
		namespace := taskNamespace(owner)
		for after := ""; ; {
			// The namespace is derived from a verified project ID and the
			// cursor is either empty or a key from the preceding page.
			rows, _ := db.Scan(namespace, after, MaxPageSize)
			for _, row := range rows {
				task, err := decodeReservationTask(namespace, row.Key, row.Value)
				if err != nil {
					return err
				}
				if requested != nil && task.ID != *requested || task.ID == delivering || task.Phase != a.Phase || task.Status != StatusQueued || task.Stopped ||
					admission.task.ID != "" && !precedesForAdmission(task, admission.task) {
					continue
				}
				checked := eligibilityRecords{view: db, conditions: slices.Clone(observed.conditions)}
				checked.conditions = append(checked.conditions, store.Condition{Namespace: namespace, Key: row.Key, Expected: row.Value})
				ready, err := flowCardReady(&checked, task, graph, a.Done, "")
				if err != nil {
					return err
				}
				if ready {
					admission = reservationAdmission{head: head, priorHead: raw, controlTime: control.UpdatedAt,
						task: task, conditions: checked.conditions, autopilot: a}
				}
			}
			if len(rows) < MaxPageSize {
				return nil
			}
			after = rows[len(rows)-1].Key
		}
	})
	if err != nil {
		return Reservation{}, Task{}, err
	}
	if admission.task.ProjectID == "" {
		if requested != nil {
			return Reservation{}, Task{}, ErrConflict
		}
		return Reservation{}, Task{}, nil
	}
	claim, err := (&Reservations{local: l}).publishAdmission(admission)
	return claim, admission.task, err
}

func flowCardReady(db *eligibilityRecords, task Task, graph taskGraph, done Phase, own ClaimID) (bool, error) {
	active, activeErr := db.Get(reservationActiveNamespace, reservationActiveKey(task.ProjectID, task.ID))
	hold, holdErr := db.Get(TodoistPlacementHoldNamespace, string(task.ID))
	if err := errors.Join(activeErr, holdErr); err != nil || string(active) != string(own) || hold != nil {
		return false, err
	}
	native, err := readNativeSession(db, task.ProjectID, task.ID)
	if err != nil || native != nil && native.Held() {
		return false, err
	}
	for _, id := range graph.Dependencies[task.ID] {
		p, _, err := readStoredTask(db, task.ProjectID, id, decodeReservationTask)
		if err != nil || p.Phase != done || p.Status != StatusComplete {
			return false, err
		}
	}
	return true, nil
}

func (a autopilotClaim) adapter() string {
	if a.Harness == "claude-code" {
		return "claude"
	}
	return a.Harness
}

func checkAutopilotLaunch(db *eligibilityRecords, binding runClaimObservation, graph taskGraph, launch *harnessLaunchSpec) error {
	a, task := binding.claim.Autopilot, binding.task
	if launch == nil || launch.adapter != a.adapter() || binding.control.State != ExecutionEnabled ||
		task.Status != StatusQueued || task.Phase != a.Phase || task.Stopped || task.Revision == math.MaxUint64 {
		return ErrConflict
	}
	if err := checkAutopilot(db, task.ProjectID, a); err != nil {
		return err
	}
	if binding.claim.TaskID == "" {
		return nil
	}
	ready, err := flowCardReady(db, task, graph, a.Done, binding.claim.ID)
	if !ready {
		return errors.Join(ErrConflict, err)
	}
	return nil
}
