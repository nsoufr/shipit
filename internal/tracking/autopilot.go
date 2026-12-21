package tracking

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	autopilotNamespace         = "execution.autopilot"
	autopilotDefaultsNamespace = "execution.autopilot_defaults"
)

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
	case state.Enabled && (v.ExecutionPaused || v.ObservationUnavailable):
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
	prepare := func(db store.RecordView) ([]store.Change, []store.NewEvent, error) {
		p, _, err := read(db, projectNamespace, string(v.ProjectID), decodeProjectRecord)
		if err != nil {
			return nil, nil, err
		}
		record, _, err := read(db, flowNamespace, string(v.ProjectID), decodeFlowAcceptance)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, nil, err
		}
		if v.AcceptedDigest != record.Manifest.Digest && record.Manifest.Digest == "" {
			return nil, nil, ErrConflict
		}
		v = v.withAcceptance(record)
		control, _, err := readProjectExecution(db, v.ProjectID)
		if err != nil {
			return nil, nil, err
		}
		v.ExecutionPaused = control.State != ExecutionEnabled
		clear(v.Autopilots)
		var changes []store.Change
		var events []store.NewEvent
		var defaults bool
		if p.AutopilotDefaults {
			// Older registrations can initialize once when first observed.
			// Record consumption separately from the project metadata.
			key := string(v.ProjectID)
			// The project read already validated the key.
			initialized, _ := db.Get(autopilotDefaultsNamespace, key)
			if initialized == nil {
				defaults = record.Manifest.Digest == ""
				change, _ := deliveryWrite(autopilotDefaultsNamespace, key, true)
				changes = append(changes, change)
			}
		}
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
				state = AutopilotState{Enabled: defaults && declared.Autopilot.Default == "on", Revision: 1}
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
		if len(changes) != 0 && len(events) == 0 {
			_, event := deliveryWrite(autopilotDefaultsNamespace, string(v.ProjectID), true)
			events = append(events, event)
		}
		return changes, events, nil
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

type retryPolicy struct {
	Retries      int   `json:"attempts"`
	BackoffNanos int64 `json:"backoff_nanos"`
}

type autopilotClaim struct {
	Retry     retryPolicy `json:"retry,omitzero"`
	Phase     Phase       `json:"phase"`
	Skill     string      `json:"skill"`
	Harness   string      `json:"harness"`
	Digest    string      `json:"digest,omitempty"`
	Done      Phase       `json:"done"`
	AfterDone string      `json:"after_done,omitempty"`
	Revision  uint64      `json:"revision"`
	// Manual marks an operator trigger and Actor names it. Attempt counts
	// the run within its retry series, from 1; zero when not a series.
	Manual  bool   `json:"manual,omitempty"`
	Actor   string `json:"actor,omitempty"`
	Attempt int    `json:"attempt,omitempty"`
}

func (a autopilotClaim) valid() bool {
	return (a.Retry == (retryPolicy{}) || a.Retry.Retries >= 0 && a.Retry.Retries <= 10 &&
		a.Retry.BackoffNanos >= int64(10*time.Second) && a.Retry.BackoffNanos <= int64(time.Hour)) &&
		flow.ValidName(string(a.Done)) && flow.ValidName(string(a.Phase)) && flow.ValidName(a.Skill) &&
		(a.Harness == "codex" || a.Harness == "claude-code") &&
		(a.Digest == "" || flow.ValidDigest(a.Digest)) && a.Revision > 0 && a.validLaterPhases() && a.validTrigger()
}

// An omitted attempt keeps older claims readable. A manual claim names its
// actor and always runs with the phase's retry policy.
func (a autopilotClaim) validTrigger() bool {
	series := a.Retry != (retryPolicy{})
	return a.Attempt >= 0 && (series && a.Attempt <= a.Retry.Retries+1 || !series && a.Attempt == 0) &&
		a.Manual == (a.Actor != "") && (!a.Manual || series && a.Attempt > 0 && ValidInboxActor(a.Actor))
}

// An omitted list keeps old claims readable for recovery and limits any
// prerequisite proof to completion in the recorded done phase.
func (a autopilotClaim) validLaterPhases() bool {
	if a.AfterDone == "" {
		return true
	}
	names := strings.Split(a.AfterDone, "/")
	if len(names) > 31 {
		return false
	}
	seen := map[string]bool{string(a.Done): true}
	for _, name := range names {
		if !flow.ValidName(name) || name == "overview" || seen[name] {
			return false
		}
		seen[name] = true
	}
	return true
}

func checkAutopilot(db recordGetter, owner project.ID, a autopilotClaim) error {
	if err := checkFlowDigest(db, owner, a.Digest, string(a.Phase)); err != nil {
		return err
	}
	if a.Digest == "" {
		user, _, err := read(db, userFlowNamespace, string(owner), decodeUserFlow)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if user.Name != "" && (!user.Definition.AllowsStatus(string(a.Phase), "running") ||
			!user.Definition.AllowsStatus(string(a.Phase), "failed")) {
			return ErrConflict
		}
	}
	state, err := readAutopilot(db, owner, string(a.Phase))
	if err != nil {
		return err
	}
	if !state.Enabled && !a.Manual || state.Revision != a.Revision {
		return ErrConflict
	}
	return nil
}

// TriggerReady reports whether an operator may trigger the phase's
// autopilot skill now. The toggle itself may be off.
func (v FlowView) TriggerReady(phase Phase) bool {
	state, declared := v.Autopilots[string(phase)]
	if !declared {
		return false
	}
	state.Enabled = true
	v.Autopilots = maps.Clone(v.Autopilots)
	v.Autopilots[string(phase)] = state
	return v.AutopilotLabel(phase) == "on"
}

type manualTrigger struct {
	revision uint64
	actor    string
}

// TriggerAutopilot admits an operator-requested run of the phase's autopilot
// skill on one queued card now, ahead of priority order. The card revision
// fences the request. A full phase refuses with ErrReservationCapacity.
func (l *Local) TriggerAutopilot(v FlowView, name string, task TaskID, revision uint64, actor string) (Reservation, Task, error) {
	if !task.Valid() || revision == 0 || !ValidInboxActor(actor) {
		return Reservation{}, Task{}, ErrInvalid
	}
	return l.selectAutopilot(v, name, &task, &manualTrigger{revision, actor})
}

// SelectAutopilot uses the same claim head and task index as the legacy
// scheduler. The phase slot follows the claim even after a card moves.
func (l *Local) SelectAutopilot(v FlowView, name string) (Reservation, Task, error) {
	return l.selectAutopilot(v, name, nil, nil)
}

// ReserveScriptRun admits an explicit invocation of a scripted phase. An empty
// task ID reserves a phase slot without creating a card.
func (l *Local) ReserveScriptRun(v FlowView, name string, task TaskID) (Reservation, Task, error) {
	return l.selectAutopilot(v, name, &task, nil)
}

func (l *Local) selectAutopilot(v FlowView, name string, requested *TaskID, trigger *manualTrigger) (Reservation, Task, error) {
	phase, declared := v.autopilotPhase(name)
	// The snapshot label is for display. Admission reads the current
	// execution control again in the same transaction as its claim fences.
	v.ExecutionPaused = false
	ready := v.AutopilotLabel(Phase(name)) == "on"
	if trigger != nil {
		ready = v.TriggerReady(Phase(name))
	}
	if !declared || !ready || requested != nil && trigger == nil && phase.Autopilot.Script == "" {
		return Reservation{}, Task{}, ErrConflict
	}
	if err := l.ensureDependencyPlacements(); err != nil {
		return Reservation{}, Task{}, err
	}
	limit := 1
	if phase.Autopilot.Concurrency != nil {
		limit = *phase.Autopilot.Concurrency
	}
	owner := v.ProjectID
	names := v.Definition.Names()
	doneAt := slices.Index(names, v.Definition.Done)
	if doneAt < 0 {
		return Reservation{}, Task{}, ErrConflict
	}
	a := autopilotClaim{Phase: Phase(phase.Name), Skill: phase.Autopilot.Skill, Harness: phase.Autopilot.Harness,
		Digest: v.AcceptedDigest, Done: Phase(v.Definition.Done), AfterDone: strings.Join(names[doneAt+1:], "/"),
		Revision: v.Autopilots[phase.Name].Revision}
	// Explicit script invocations carry caller-supplied input. The queue
	// worker retries its own admissions, which can be reconstructed from the
	// card. A manual trigger starts a new series with the phase's policy.
	if requested == nil || trigger != nil {
		retries, delay := phase.Autopilot.RetryPolicy()
		a.Retry = retryPolicy{retries, int64(delay)}
	}
	if trigger != nil {
		a.Manual, a.Actor = true, trigger.actor
	}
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
		if usage.phases[a.Phase].count >= limit {
			return ErrReservationCapacity
		}
		admission = reservationAdmission{head: head, priorHead: raw, controlTime: control.UpdatedAt,
			conditions: observed.conditions, autopilot: a}
		if requested != nil && *requested == "" {
			admission.task = Task{ProjectID: owner, Phase: a.Phase, Status: StatusQueued}
			return nil
		}
		graph, _, err := readTaskGraphScoped(&observed, owner, false)
		if err != nil {
			return err
		}
		namespace := taskNamespace(owner)
		var fault error
		for after := ""; ; {
			// The namespace is derived from a verified project ID and the
			// cursor is either empty or a key from the preceding page.
			rows, _ := db.Scan(namespace, after, MaxPageSize)
			for _, row := range rows {
				if requested != nil && row.Key != string(*requested) {
					continue
				}
				task, err := decodeReservationTask(namespace, row.Key, row.Value)
				if err != nil {
					fault = err
					continue
				}
				if requested == nil && task.Retry.Attempt > 0 && l.now().Before(task.Retry.NotBefore) || task.Phase != a.Phase || task.Status != StatusQueued || task.Stopped ||
					trigger != nil && task.Revision != trigger.revision ||
					admission.task.ID != "" && !precedesForAdmission(task, admission.task) {
					continue
				}
				checked := eligibilityRecords{view: db, conditions: slices.Clone(observed.conditions)}
				checked.conditions = append(checked.conditions, store.Condition{Namespace: namespace, Key: row.Key, Expected: row.Value})
				if err := validateSplitPublication(&checked, owner, task.ID, task); err != nil {
					fault = err
					continue
				}
				ready, err := flowCardReady(&checked, task, graph, a, "")
				if err != nil {
					fault = err
					continue
				}
				if ready {
					admission = reservationAdmission{head: head, priorHead: raw, controlTime: control.UpdatedAt,
						task: task, conditions: checked.conditions, autopilot: a}
				}
			}
			if len(rows) < MaxPageSize {
				if admission.task.ID == "" {
					return fault
				}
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
	if a.Retry != (retryPolicy{}) {
		// Count this run within its series. A manual run starts a new one;
		// a series that outlived a smaller policy stays within its limit.
		admission.autopilot.Attempt = 1
		if trigger == nil {
			admission.autopilot.Attempt = min(admission.task.Retry.Attempt+1, a.Retry.Retries+1)
		}
	}
	claim, err := (&Reservations{local: l}).publishAdmission(&admission)
	return claim, admission.task, err
}

func flowCardReady(db *eligibilityRecords, task Task, graph taskGraph, a autopilotClaim, own ClaimID) (bool, error) {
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
		_, reached, err := autopilotPrerequisite(db, task, id, a)
		if err != nil || !reached {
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
	ready, err := flowCardReady(db, task, graph, a, binding.claim.ID)
	if !ready {
		return errors.Join(ErrConflict, err)
	}
	return nil
}
