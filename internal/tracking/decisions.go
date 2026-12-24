package tracking

import (
	jsonv2 "encoding/json/v2"
	"math"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

type DecisionAction string

const (
	Release         DecisionAction = "release"
	Repair          DecisionAction = "repair"
	RetryQA         DecisionAction = "retry_qa"
	ReturnToShaping DecisionAction = "return_to_shaping"
	Stop            DecisionAction = "stop"
	// Complete records the user's attestation that the task's work was
	// done outside Shipit's workflow. It is not a delivery.
	Complete DecisionAction = "complete"
)

type HumanDecision struct {
	ProjectID               project.ID             `json:"project_id"`
	TaskID                  TaskID                 `json:"task_id"`
	Version                 uint64                 `json:"version"`
	ReviewedRevision        uint64                 `json:"reviewed_revision"`
	Action                  DecisionAction         `json:"action"`
	Actor                   string                 `json:"actor"`
	Plan                    PlanVersion            `json:"plan,omitzero"`
	PR                      PRRevision             `json:"pr,omitzero"`
	RecordedAt              time.Time              `json:"recorded_at"`
	InvestigationFailure    RunID                  `json:"investigation_failure,omitempty"`
	PriorInvestigationRetry RunID                  `json:"prior_investigation_retry,omitempty"`
	SplitChild              bool                   `json:"split_child,omitempty"`
	Handoff                 *ImplementationHandoff `json:"handoff,omitempty"`
	QABaseRecovery          *QABaseRecovery        `json:"qa_base_recovery,omitempty"`
	PRSource                string                 `json:"pr_source,omitempty"`
	Note                    string                 `json:"note,omitempty"`
	Commits                 CommitRefs             `json:"commits,omitzero"`
	// Reopened marks a return to shaping from a stopped or completed task,
	// which hands the task to the user instead of queueing an investigation.
	Reopened bool `json:"reopened,omitempty"`
}

// QABaseRecovery is the reviewed baseline that a changed base branch made
// stale, in decisions that retried QA at the same pull request head.
type QABaseRecovery struct {
	Baseline struct {
		Run    RunID
		Report InboxArtifactRef
	} `json:"baseline"`
	Previous QAPullSubject `json:"previous"`
	Current  QAPullSubject `json:"current"`
}

// QAPullSubject is both sides of a pull request that QA reviewed.
type QAPullSubject struct {
	Pull struct {
		Repository QARepository
		Number     int
	}
	ID   int64
	Head QABranch
	Base QABranch
}

type QABranch struct {
	Repository QARepository
	Branch     string
	SHA        string
}

type QARepository struct {
	Owner string `json:"owner"`
	Name  string `json:"name"`
	ID    int64  `json:"id"`
}

func (r QABaseRecovery) valid(pr PRRevision) bool {
	return r.Baseline.Run.Valid() && r.Baseline.Report.ID.Valid() && r.Previous.Head.SHA == pr.Revision &&
		r.Previous.Head == r.Current.Head && r.Previous.Base != r.Current.Base &&
		ValidResourceCommit(r.Previous.Base.SHA) && ValidResourceCommit(r.Current.Base.SHA)
}

// checkArchivedPlan verifies the original committed version under its task.
func checkArchivedPlan(db recordGetter, task Task, plan PlanVersion) error {
	head, _, err := readArtifactHead(db, task.ProjectID, task.ID, plan.ArtifactID)
	if err == ErrNotFound || err == nil && plan.Version > head {
		return store.ErrCorrupt
	}
	if err != nil {
		return err
	}
	_, _, err = readArtifactVersion(db, task.ProjectID, task.ID, plan.ArtifactID, plan.Version)
	return inboxReferenceError(err)
}

func (l *Local) GetTaskDecision(owner project.ID, taskID TaskID, version uint64) (HumanDecision, error) {
	if version == 0 {
		return HumanDecision{}, ErrInvalid
	}
	task, err := l.GetTask(owner, taskID)
	if err != nil {
		return HumanDecision{}, err
	}
	if version > task.DecisionVersion {
		return HumanDecision{}, ErrNotFound
	}
	return readDecision(l.db, task, version)
}

func readDecision(db recordGetter, task Task, version uint64) (HumanDecision, error) {
	decision, _, err := read(db, decisionNamespace(task.ProjectID, task.ID), versionKey(version), decisionDecoder(db, task))
	if err == ErrNotFound {
		return HumanDecision{}, store.ErrCorrupt
	}
	return decision, err
}

func (l *Local) ListTaskDecisions(owner project.ID, taskID TaskID, page PageRequest) (Page[HumanDecision], error) {
	task, err := l.GetTask(owner, taskID)
	if err != nil {
		return Page[HumanDecision]{}, err
	}
	return listCommittedVersions(l.db, decisionNamespace(owner, taskID), task.DecisionVersion, page, decisionDecoder(l.db, task))
}

func (a DecisionAction) valid() bool {
	switch a {
	case Release, Repair, RetryQA, ReturnToShaping, Stop, Complete:
		return true
	default:
		return false
	}
}

func decisionNamespace(owner project.ID, task TaskID) string {
	return historyNamespace("decisions", owner, task)
}

// Valid reports whether the fields and subjects can describe a decision at its sequence version.
// Checks requiring the owning task or persisted artifact history are separate.
func (d HumanDecision) Valid() bool {
	if !d.ProjectID.Valid() || !d.TaskID.Valid() || d.Version == 0 ||
		d.ReviewedRevision < d.Version || d.ReviewedRevision == math.MaxUint64 ||
		!d.Action.valid() || !validText(d.Actor, "") || !d.Plan.Valid() || !d.PR.Valid() || d.RecordedAt.IsZero() ||
		!validDecisionPRSource(d.Action, d.Plan, d.PR, d.PRSource) || !validCompletion(d.Action, d.Note, d.Commits) {
		return false
	}
	// Only a plan-free return to shaping retries a failed investigation.
	// Reopening a stopped or completed task records no failure.
	if d.InvestigationFailure != "" && (d.Action != ReturnToShaping || d.Plan != (PlanVersion{}) || d.Reopened) ||
		d.Reopened && d.Action != ReturnToShaping ||
		d.InvestigationFailure != "" && !d.InvestigationFailure.Valid() ||
		d.PriorInvestigationRetry != "" && (!d.PriorInvestigationRetry.Valid() || d.Version == 1) {
		return false
	}
	if d.Handoff != nil && (!d.Handoff.valid(d.ProjectID, d.TaskID) || d.Plan == (PlanVersion{}) ||
		d.Action == Stop || d.Action == ReturnToShaping || d.Action == Complete) {
		return false
	}
	if d.QABaseRecovery != nil && (d.Action != RetryQA || !d.QABaseRecovery.valid(d.PR) || d.ReviewedRevision < 3) {
		return false
	}
	return validDecisionSubjects(d) && (!d.SplitChild || d.Action != Release && d.Action != Repair && d.Action != RetryQA || d.Handoff != nil)
}

func validDecisionPRSource(action DecisionAction, plan PlanVersion, pr PRRevision, source string) bool {
	return source == "" || action == RetryQA && plan == (PlanVersion{}) && pr != (PRRevision{}) && project.ID(source).Valid()
}

var decisionDecodeOptions = jsonv2.JoinOptions(
	jsonv2.RejectUnknownMembers(true),
	jsonv2.WithUnmarshalers(jsonv2.UnmarshalFunc(unmarshalInboxTime)),
)

func decisionRecordDecoder(task Task) func(string, string, []byte) (HumanDecision, error) {
	return func(namespace, key string, value []byte) (HumanDecision, error) {
		var decision HumanDecision
		if jsonv2.Unmarshal(value, &decision, decisionDecodeOptions) != nil ||
			!decision.Valid() || decisionNamespace(decision.ProjectID, decision.TaskID) != namespace ||
			key != versionKey(decision.Version) || decision.ReviewedRevision >= task.Revision {
			return HumanDecision{}, store.ErrCorrupt
		}
		if !task.validDecisionSubjects(decision) {
			return HumanDecision{}, store.ErrCorrupt
		}
		return decision, nil
	}
}

func decisionDecoder(db recordGetter, task Task) func(string, string, []byte) (HumanDecision, error) {
	decode := decisionRecordDecoder(task)
	return func(namespace, key string, value []byte) (HumanDecision, error) {
		decision, err := decode(namespace, key, value)
		if err != nil {
			return decision, err
		}
		// Carrying a handoff cannot replace the explicit release that selected
		// it. Follow persisted predecessors, including legacy nil handoffs,
		// until an explicit decision ends the carry. Decode each once here.
		for carried := decision; carried.Version > 1 && (carried.Action == Repair || carried.Action == RetryQA); {
			prior, _, err := read(db, namespace, versionKey(carried.Version-1), decode)
			if err != nil || !carried.ReachableAfter(prior) {
				return HumanDecision{}, store.ErrCorrupt
			}
			carried = prior
		}
		if decision.InvestigationFailure != "" {
			row, err := readInvestigationFailure(db, task, decision.InvestigationFailure, decision.ReviewedRevision, decision.Version)
			if err != nil || row.RetryVersion != decision.Version {
				return HumanDecision{}, store.ErrCorrupt
			}
		}
		if decision.PriorInvestigationRetry != "" {
			row, err := readInvestigationFailure(db, task, decision.PriorInvestigationRetry, decision.ReviewedRevision, 0)
			if err != nil || row.RetryVersion >= decision.Version {
				return HumanDecision{}, store.ErrCorrupt
			}
			prior, _, err := read(db, namespace, versionKey(row.RetryVersion), decode)
			if err != nil || prior.InvestigationFailure != decision.PriorInvestigationRetry ||
				prior.ReviewedRevision < row.TransitionRevision || prior.ReviewedRevision >= decision.ReviewedRevision {
				return HumanDecision{}, store.ErrCorrupt
			}
		}

		if plan := decision.Plan; plan != (PlanVersion{}) {
			if err := checkArchivedPlan(db, task, plan); err != nil {
				return HumanDecision{}, err
			}
		}
		if decision.Handoff != nil {
			repo, _, err := read(db, projectRepositoryNamespace, string(task.ProjectID), decodeProjectRepository)
			if err != nil || repo != decision.Handoff.Repository {
				return HumanDecision{}, store.ErrCorrupt
			}
			if decision.SplitChild {
				parent := Task{ProjectID: task.ProjectID, ID: task.Split.ParentID}
				if err := checkArchivedPlan(db, parent, task.Split.SharedPlan); err != nil {
					return HumanDecision{}, err
				}
			}
		}
		return decision, nil
	}
}

func (task Task) validDecisionSubjects(decision HumanDecision) bool {
	// A linked PR's identity is permanent. Its head can change, and
	// decisions recorded before linking can have an empty PR subject.
	if decision.SplitChild != (task.Split != (SplitOrigin{})) || decision.PR.Identity != "" && decision.PR.Identity != task.PR.Identity ||
		decision.Version == task.DecisionVersion && decision.investigationRetry() != task.LastInvestigationRetry {
		return false
	}
	hasPlan := decision.Plan != (PlanVersion{})
	latest := decision.Version == task.DecisionVersion
	switch {
	case !task.FlowCard && latest && (task.Stopped || decision.Action == Stop):
		// Only a later decision reopens or completes a stopped task.
		return task.Stopped && decision.Action == Stop && decision.Plan == task.Plan && decision.PR == task.PR
	case !task.FlowCard && latest && (task.CompletedOutside() || decision.Action == Complete):
		return task.CompletedOutside() && decision.Action == Complete && decision.Plan == task.Plan && decision.PR == task.PR
	case decision.Action == Stop || decision.Action == Complete:
		// Both reference the subjects selected when they were recorded,
		// for internal and external tasks alike.
		return true
	case decision.Action == RetryQA:
		return hasPlan != task.ExternalReview
	default:
		// Release, Repair, and ReturnToShaping require an internal plan.
		return !task.ExternalReview
	}
}
