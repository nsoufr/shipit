package tracking

import (
	json "encoding/json/v2"
	"errors"
	"strings"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

// RunID identifies an execution attempt in its own namespace.
type RunID string

// Valid reports whether id has the local run identifier format.
func (id RunID) Valid() bool {
	suffix, found := strings.CutPrefix(string(id), "run_")
	return found && validID(suffix)
}

// RunState describes the persisted stage of the launch barrier.
type RunState string

const (
	// RunPrepared has a claim binding and has never been granted launch intent.
	RunPrepared RunState = "prepared"
	// RunLaunchIntended means an external launch may have occurred.
	RunLaunchIntended RunState = "launch_intended"
)

// Run records the exact queued task subject bound to a claim. An intent is
// durable before launch and carries no process acknowledgement or result.
type Run struct {
	Skill                  string            `json:"skill,omitempty"`
	ID                     RunID             `json:"id"`
	ProjectID              project.ID        `json:"project_id"`
	ClaimID                ClaimID           `json:"claim_id"`
	TaskID                 TaskID            `json:"task_id"`
	TaskRevision           uint64            `json:"task_revision"`
	Phase                  Phase             `json:"phase"`
	Plan                   PlanVersion       `json:"plan"`
	PR                     PRRevision        `json:"pr"`
	DecisionVersion        uint64            `json:"decision_version"`
	BuildDecisionVersion   uint64            `json:"build_decision_version"`
	Revision               uint64            `json:"revision"`
	State                  RunState          `json:"state"`
	CreatedAt              time.Time         `json:"created_at"`
	LaunchIntentAt         time.Time         `json:"launch_intent_at,omitzero"`
	HarnessAdapter         string            `json:"harness_adapter,omitempty"`
	QACorrectness          bool              `json:"qa_correctness,omitempty"`
	QASpecialized          QASpecializedKind `json:"qa_specialized,omitempty"`
	QABaseline             bool              `json:"qa_baseline,omitempty"`
	Build                  bool              `json:"build,omitempty"`
	TAD                    bool              `json:"tad,omitempty"`
	Investigation          bool              `json:"investigation,omitempty"`
	LastInvestigationRetry RunID             `json:"last_investigation_retry,omitempty"`
}

func (run Run) qaRunningStage() bool { return run.QACorrectness || run.QASpecialized != "" }

func (run Run) qaStage() bool { return run.QABaseline || run.qaRunningStage() }

// BindRun records a prepared run for an intact active claim (revision one)
// at its exact queued task revision. Replaying the original request returns
// the current run without mutation, even after the claim is released. If the
// canonical run exists without its binding index, binding reports corruption.
// A concurrent publication conflict must be handled by the caller. Binding
// allocates no capacity and grants no launch authority.
func (l *Local) BindRun(owner project.ID, id ClaimID, claimRevision uint64) (Run, error) {
	return l.bindRun(owner, id, claimRevision, nil, nil, nil)
}

func (l *Local) bindRun(owner project.ID, id ClaimID, claimRevision uint64, investigation *InvestigationSpec, build *BuildSpec, qa *QABaselineSpec) (Run, error) {
	if !owner.Valid() || !id.Valid() || claimRevision == 0 {
		return Run{}, ErrInvalid
	}
	if claimRevision != 1 {
		return Run{}, ErrConflict
	}
	runID := runIDForClaim(id)
	var run Run
	var binding runClaimObservation
	var observed eligibilityRecords
	var purposeChanges []store.Change
	var purposeEvent store.NewEvent
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		var err error
		run, binding, err = readRunForBinding(&observed, owner, id)
		if err != nil {
			return err
		}
		if run.ID != "" {
			if run.TAD || run.Investigation != (investigation != nil) || run.Build != (build != nil) || run.qaStage() != (qa != nil) {
				return ErrConflict
			}
			if investigation != nil {
				row, err := readInvestigation(&observed, owner, run.ID)
				if err != nil || row.InvestigationSpec != *investigation {
					return errors.Join(ErrConflict, err)
				}
			}
			if qa != nil {
				row, err := readRunQAStage(&observed, run)
				if err != nil || row.QABaselineSpec != *qa {
					return errors.Join(ErrConflict, err)
				}
			}
			if build != nil {
				row, err := readBuild(&observed, owner, run.ID)
				if err != nil || row.BuildSpec != *build {
					return errors.Join(ErrConflict, err)
				}
			}
			return nil
		}
		var specialized QASpecializedKind
		if qa != nil {
			specialized = qa.Specialized.Kind
		}
		if binding.claim.QASpecialized != specialized || binding.claim.Revision != claimRevision || binding.task.Revision != binding.claim.TaskRevision ||
			binding.claim.QACorrectness != (qa != nil && qa.correctness()) {
			return ErrConflict
		}
		if a := binding.claim.Autopilot; a.Phase != "" {
			if investigation != nil || build != nil || qa != nil || binding.task.Phase != a.Phase {
				return ErrConflict
			}
			return checkAutopilot(&observed, owner, a)
		}
		_, _, err = readEligibilitySubjects(&observed, binding.task, binding.claim)
		if err == nil && build != nil {
			selected := Run{ID: runID, ProjectID: owner, TaskID: binding.task.ID}
			purposeChanges, purposeEvent, err = bindBuild(&observed, selected, binding.task, *build)
		}
		if err == nil && qa != nil {
			selected := Run{ID: runID, ProjectID: owner, TaskID: binding.task.ID}
			purposeChanges, purposeEvent, err = bindQABaseline(&observed, selected, binding.task, *qa)
		}
		return err
	})
	if err != nil {
		return Run{}, err
	}
	if run.ID != "" {
		return run, nil
	}

	at, err := l.executionMutationTime(binding.claim.ReservedAt, binding.control.UpdatedAt)
	if err != nil {
		return Run{}, err
	}
	task := binding.task
	run = Run{
		ID: runID, ProjectID: owner, ClaimID: id, Skill: binding.claim.Autopilot.Skill,
		TaskID: task.ID, TaskRevision: task.Revision, Phase: task.Phase, Plan: task.Plan, PR: task.PR,
		DecisionVersion: task.DecisionVersion, BuildDecisionVersion: task.BuildDecisionVersion,
		Revision: 1, State: RunPrepared, CreatedAt: at,
		Investigation:          investigation != nil,
		Build:                  build != nil,
		QABaseline:             qa != nil && !qa.runningStage(),
		QACorrectness:          binding.claim.QACorrectness,
		QASpecialized:          binding.claim.QASpecialized,
		LastInvestigationRetry: task.LastInvestigationRetry,
	}
	index := store.Change{Namespace: runBindingNamespace(owner), Key: string(id), Value: []byte(run.ID)}
	changes := []store.Change{index}
	var events []store.NewEvent
	if investigation != nil {
		if !investigationPhase(run.Phase) {
			return Run{}, ErrConflict
		}
		conditions, change, event := investigationBinding(run, *investigation)
		observed.conditions = append(observed.conditions, conditions...)
		changes, events = append(changes, change), append(events, event)
	}
	if build != nil || qa != nil {
		changes, events = append(changes, purposeChanges...), append(events, purposeEvent)
	}
	return l.publishRun(run, observed.conditions, changes, nil, events...)
}

// RecordLaunchIntent grants launch once to the trusted runtime following a
// confirmed prepared-to-intended write. A replay at the current intended
// revision is read-only and returns false. Stale revisions conflict. After
// any error or loss of the result, rereading intent grants no permission to
// launch. The proof reader follows the same contract as eligibility.
func (l *Local) RecordLaunchIntent(owner project.ID, id RunID, revision uint64, proofs DependencyProofReader) (Run, bool, error) {
	return l.recordLaunchIntent(owner, id, revision, proofs, nil)
}

func (l *Local) recordLaunchIntent(owner project.ID, id RunID, revision uint64, proofs DependencyProofReader, launch *harnessLaunchSpec) (Run, bool, error) {
	if !owner.Valid() || !id.Valid() || revision == 0 {
		return Run{}, false, ErrInvalid
	}
	var run Run
	var task Task
	var investigation Investigation
	var build Build
	var qa QABaseline
	var tad TADAttempt
	var controlTime time.Time
	var observed eligibilityRecords
	err := l.db.ReadRecords(func(view store.RecordView) error {
		observed.view = view
		var binding runClaimObservation
		var err error
		run, binding, err = readRun(&observed, owner, id)
		if err != nil {
			return err
		}
		if run.Revision != revision {
			return ErrConflict
		}
		if run.State == RunLaunchIntended {
			return nil
		}
		resources, err := readRunResources(&observed, owner, id)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		if err == nil && resources.State != ResourcesReady {
			return ErrConflict
		}
		if launch != nil {
			if resources.Revision != launch.resourceRevision {
				return ErrConflict
			}
			if _, err := readHarnessRow(&observed, owner, id); !errors.Is(err, ErrNotFound) {
				return store.ErrCorrupt
			}
		}
		if binding.claim.Revision != 1 || binding.task.Revision != run.TaskRevision {
			return ErrConflict
		}
		if run.TAD {
			controlTime = binding.control.UpdatedAt
			tad, err = checkTADLaunch(&observed, binding, run, resources, launch)
			return err
		}
		graph, _, err := readTaskGraph(&observed, owner)
		if err != nil {
			return err
		}
		if run.Skill != "" {
			task, controlTime = binding.task, binding.control.UpdatedAt
			return checkAutopilotLaunch(&observed, binding, graph, launch)
		}
		if run.Investigation || run.Build || run.qaStage() {
			replaced, err := legacyPhaseReplaced(&observed, flow.Definition{}, owner, binding.task.Phase)
			if err != nil || replaced {
				return errors.Join(ErrConflict, err)
			}
		}
		snapshot, _, err := l.Eligibility(proofs).inspectObserved(&observed, binding.control, graph, binding.task, binding.claim, run.qaRunningStage())
		if err != nil {
			return err
		}
		if !snapshot.Eligible() {
			return ErrConflict
		}
		if run.Investigation {
			investigation, err = readInvestigation(&observed, owner, id)
			if err != nil || resources.CommonDir != investigation.CommonDir || resources.Commit != investigation.Commit {
				return errors.Join(ErrConflict, err)
			}
		}
		if run.Build {
			build, err = readBuild(&observed, owner, id)
			if err != nil || resources.CommonDir != build.Repository.CommonDir || resources.Commit != build.Source {
				return errors.Join(ErrConflict, err)
			}
		}
		if run.qaStage() {
			qa, err = readRunQAStage(&observed, run)
			if err != nil || resources.CommonDir != qa.Repository.CommonDir || resources.Commit != qa.Subject.Head.SHA {
				return errors.Join(ErrConflict, err)
			}
			if err := checkPRObservation(&observed, binding.task, qa.Subject); err != nil {
				return err
			}
			held, err := readNativeSession(&observed, owner, binding.task.ID)
			if err != nil || held != nil && held.Held() {
				return errors.Join(ErrConflict, err)
			}
			if run.qaRunningStage() {
				latest, err := readLatestQARow(&observed, owner, run.TaskID, qa.namespace())
				if err != nil || latest.RunID != run.ID {
					return errors.Join(ErrConflict, err)
				}
				if err := checkRunningQADependencies(&observed, binding.task, qa); err != nil {
					return err
				}
			}
		}
		task = binding.task
		controlTime = binding.control.UpdatedAt
		return nil
	})
	if err != nil {
		return Run{}, false, err
	}
	if run.State == RunLaunchIntended {
		return run, false, nil
	}

	at, err := l.executionMutationTime(run.CreatedAt, controlTime)
	if err != nil {
		return Run{}, false, err
	}
	run.LaunchIntentAt, run.Revision, run.State = at, 2, RunLaunchIntended
	if launch != nil {
		run.HarnessAdapter = launch.adapter
	}
	changes, events, err := l.investigationLaunch(investigation, run, task, launch)
	if err != nil {
		return Run{}, false, err
	}
	if run.Skill != "" && run.TaskID != "" {
		m := l.cardMutation(task, nil, task.Phase, StatusRunning, "task.run_started", "shipit", run.Skill, run.ID)
		change, _ := deliveryWrite(taskNamespace(owner), string(task.ID), m.Task)
		audit, _ := json.Marshal(m.Audit)
		changes, events = append(changes, change), append(events, store.NewEvent{Namespace: auditNamespace, Data: audit})
	}
	if run.Build {
		if launch == nil || build.adapter() != launch.adapter || build.Outcome != "" {
			return Run{}, false, ErrConflict
		}
		change, event, err := l.buildTaskWrite(task, []WorkflowStep{StartBuild}, task.PR)
		if err != nil {
			return Run{}, false, err
		}
		changes, events = append(changes, change), append(events, event...)
	}
	if run.qaStage() {
		if launch == nil || qa.adapter() != launch.adapter || qa.Outcome != "" {
			return Run{}, false, ErrConflict
		}
		if run.QABaseline {
			change, event, err := l.buildTaskWrite(task, []WorkflowStep{StartQA}, task.PR)
			if err != nil {
				return Run{}, false, err
			}
			changes, events = append(changes, change), append(events, event...)
		}
	}
	if run.TAD {
		tad.LaunchAt = at
		change, event := deliveryWrite(tadAttempts(owner), string(run.ID), tad)
		changes, events = append(changes, change), append(events, event)
	}
	result, err := l.publishRun(run, observed.conditions, changes, launch, events...)
	return result, err == nil, err
}

// GetRun reads one run in its project scope.
func (l *Local) GetRun(owner project.ID, id RunID) (Run, error) {
	if !owner.Valid() || !id.Valid() {
		return Run{}, ErrInvalid
	}
	var run Run
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		run, _, err = readRun(view, owner, id)
		return err
	})
	return run, err
}

// RunForClaim resolves a recorded binding for one exact claim. ErrNotFound
// means no binding was recorded at that key. A damaged index can hide a run;
// missing metadata alone cannot establish the absence of external processes.
func (l *Local) RunForClaim(owner project.ID, id ClaimID) (Run, error) {
	if !owner.Valid() || !id.Valid() {
		return Run{}, ErrInvalid
	}
	var run Run
	err := l.db.ReadRecords(func(view store.RecordView) error {
		var err error
		run, _, err = readBoundRun(view, owner, id)
		return err
	})
	return run, err
}

// ListRuns reads one bounded page ordered by run ID within the project.
func (l *Local) ListRuns(owner project.ID, request PageRequest) (Page[Run], error) {
	var page Page[Run]
	err := l.db.ReadRecords(func(view store.RecordView) error {
		if _, _, err := readProject(view, owner); err != nil {
			return err
		}
		// Several released claims can resolve the same current active claim.
		activeIDs := make(map[ClaimID]struct{})
		var head reservationHead
		var seen reservationObservation
		var err error
		page, err = list(view, runNamespace(owner), request, func(key string) bool { return RunID(key).Valid() },
			func(namespace, key string, value []byte) (Run, error) {
				run, err := decodeRun(namespace, key, value)
				if err != nil {
					return Run{}, err
				}
				binding, err := validateRunReferences(view, run)
				if err != nil {
					return Run{}, err
				}
				head = binding.head
				if binding.active.ID != "" {
					activeIDs[binding.active.ID] = struct{}{}
					seen.noteMutation(binding.active.ReservedAt)
				}
				if binding.claim.Revision == 2 {
					seen.released++
					seen.noteMutation(binding.claim.ReleasedAt)
				}
				return run, nil
			})
		if err != nil {
			return err
		}
		seen.active = uint64(len(activeIDs))
		return seen.validate(head)
	})
	if err != nil {
		return Page[Run]{}, err
	}
	return page, nil
}

func (l *Local) publishRun(run Run, conditions []store.Condition, changes []store.Change, launch *harnessLaunchSpec, audit ...store.NewEvent) (Run, error) {
	data, err := json.Marshal(runRecord{Kind: run.State, Run: run})
	changes = append(changes, store.Change{Namespace: runNamespace(run.ProjectID), Key: string(run.ID), Value: data})
	audit = append(audit, store.NewEvent{Namespace: runAuditNamespace, Data: data})
	if launch != nil {
		change, event, attemptErr := harnessWrite(newHarnessExecution(run, launch.resourceRevision))
		err = errors.Join(err, attemptErr)
		changes, audit = append(changes, change), append(audit, event)
	}
	if err != nil {
		return Run{}, ErrInvalid
	}
	err = l.db.WriteIf(conditions, changes, audit)
	if errors.Is(err, store.ErrConflict) {
		return Run{}, ErrConflict
	}
	if err != nil {
		return Run{}, err
	}
	return run, nil
}
