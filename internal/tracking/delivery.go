package tracking

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"slices"
	"strconv"
	"time"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
)

const (
	deploymentFacts   = "deployment.facts"
	taskDelivery      = "deployment.task_delivery"
	aggregateDelivery = "deployment.aggregate_delivery"
)

// DeliveryOutcome is the current delivery projection, independent of QA and TAD.
type DeliveryOutcome struct {
	State        DeliveryState `json:"state"`
	Reason       string        `json:"reason,omitempty"`
	Attempt      RunID         `json:"attempt_id,omitempty"`
	DeploymentID string        `json:"deployment_id,omitempty"`
	Revision     string        `json:"deployed_revision,omitempty"`
	ObservedAt   time.Time     `json:"observed_at,omitzero"`
	ActualAt     time.Time     `json:"deployed_at,omitzero"`
	TimeSource   string        `json:"time_source,omitempty"`
	Evidence     string        `json:"evidence,omitempty"`
	Aggregate    bool          `json:"aggregate,omitempty"`
}

type deploymentFact struct {
	Owner      project.ID `json:"project_id"`
	ID         string     `json:"deployment_id"`
	Revision   string     `json:"deployed_revision"`
	ActualAt   time.Time  `json:"deployed_at,omitzero"`
	ObservedAt time.Time  `json:"first_observed_at"`
}

type deliveryReceipt struct {
	Subject      DeliverySubject `json:"subject"`
	Attempt      RunID           `json:"attempt_id"`
	DeploymentID string          `json:"deployment_id"`
	ObservedAt   time.Time       `json:"first_observed_at"`
}

type aggregateReceipt struct {
	Decision   uint64    `json:"decision_version"`
	Children   []TaskID  `json:"children"`
	ObservedAt time.Time `json:"observed_at"`
}

type scopedAggregateReceipt struct {
	Owner project.ID `json:"project_id,omitzero"`
	Task  TaskID     `json:"task_id,omitzero"`
	aggregateReceipt
}

func deploymentKey(owner project.ID, id string) string {
	hash := sha256.Sum256([]byte(id))
	return string(owner) + "/" + hex.EncodeToString(hash[:])
}

func deliveryRecord[T any](db recordGetter, namespace, key string) (T, error) {
	var result T
	raw, err := db.Get(namespace, key)
	if raw != nil && err == nil && json.Unmarshal(raw, &result, json.RejectUnknownMembers(true)) != nil {
		err = store.ErrCorrupt
	}
	return result, err
}

func deliveryWrite(namespace, key string, value any) (store.Change, store.NewEvent) {
	raw, _ := json.Marshal(value)
	return store.Change{Namespace: namespace, Key: key, Value: raw}, store.NewEvent{Namespace: namespace, Data: raw}
}

func readDeployment(db recordGetter, owner project.ID, id string) (deploymentFact, error) {
	fact, err := deliveryRecord[deploymentFact](db, deploymentFacts, deploymentKey(owner, id))
	if err == nil && fact != (deploymentFact{}) && (fact.Owner != owner || fact.ID != id || !validBuildOID(fact.Revision) ||
		!validInboxTime(fact.ObservedAt) || !fact.ActualAt.IsZero() && (!validInboxTime(fact.ActualAt) || fact.ActualAt.After(fact.ObservedAt))) {
		err = store.ErrCorrupt
	}
	return fact, err
}

func readLeafDelivery(db recordGetter, subject DeliverySubject) (DeliveryOutcome, error) {
	receipt, err := deliveryRecord[deliveryReceipt](db, taskDelivery, buildIndexKey(subject.Owner, subject.Task))
	if err != nil || receipt.Subject != subject {
		return DeliveryOutcome{}, err
	}
	proof, err := readDeliveryReceipt(db, receipt)
	return proof.DeliveryOutcome, err
}

type deliveryProof struct {
	DeliveryOutcome
	environments []string
	services     []string
	targets      []DeliveryTarget
}

// readDeliveryReceipt validates the immutable attempt and historical accepted
// script for a particular receipt, including when it is no longer current.
func readDeliveryReceipt(db recordGetter, receipt deliveryReceipt) (deliveryProof, error) {
	subject := receipt.Subject
	fact, err := readDeployment(db, subject.Owner, receipt.DeploymentID)
	if err != nil {
		return deliveryProof{}, err
	}
	run, err := readDeliveryAttempt(db, receipt.Attempt)
	if err != nil {
		return deliveryProof{}, err
	}
	if run.Subject != subject || run.Lifecycle != "finished" || run.StopProof != "child-reaped-group-absent" || run.Reason != "" || run.Result == nil ||
		run.Result.State != DeliveryDeployed || run.Result.Revision != subject.MergedRevision ||
		run.Result.DeploymentID != fact.ID || fact.Revision != subject.MergedRevision ||
		!validInboxTime(receipt.ObservedAt) || !run.FinishedAt.Equal(receipt.ObservedAt) ||
		receipt.ObservedAt.Before(fact.ObservedAt) {
		return deliveryProof{}, store.ErrCorrupt
	}
	candidate, err := historicalDeliveryCandidate(db, run)
	if err != nil {
		return deliveryProof{}, err
	}
	if !run.Result.confirmsScope(candidate.Services, candidate.Environments) || !run.Result.confirmsGaps(candidate) {
		return deliveryProof{}, nil
	}
	source := "first_confirmed_observation"
	if !fact.ActualAt.IsZero() {
		source = "actual_deployment"
	}
	return deliveryProof{DeliveryOutcome: DeliveryOutcome{State: DeliveryDeployed, Attempt: run.ID, DeploymentID: fact.ID,
		Revision: fact.Revision, ObservedAt: fact.ObservedAt, ActualAt: fact.ActualAt, TimeSource: source,
		Evidence: run.Result.Evidence[0]}, environments: candidate.Environments, services: candidate.Services, targets: run.Result.Targets}, nil
}

func deliveryChildren(graph taskGraph, parent TaskID) []TaskID {
	var children []TaskID
	for id, owner := range graph.Parents {
		if owner == parent {
			children = append(children, id)
		}
	}
	slices.Sort(children)
	return children
}

type deliveryGetter func(string, string) ([]byte, error)

func (g deliveryGetter) Get(namespace, key string) ([]byte, error) { return g(namespace, key) }

// ReadDeliveryProof reads the exact current prerequisite and every persisted
// record it uses through the caller's transaction-fenced getter.
func ReadDeliveryProof(owner project.ID, prerequisite TaskID, get func(string, string) ([]byte, error)) (DependencyProof, error) {
	db := deliveryGetter(get)
	task, _, err := readTask(db, owner, prerequisite)
	if err != nil {
		return DependencyProof{}, err
	}
	outcome, err := inspectDelivery(db, task)
	if err != nil || outcome.State != DeliveryDeployed {
		return DependencyProof{}, err
	}
	return DependencyProof{ProjectID: owner, PrerequisiteID: prerequisite}, nil
}

func inspectDelivery(db recordGetter, task Task) (DeliveryOutcome, error) {
	if task.PR == (PRRevision{}) {
		raw, err := db.Get(aggregateDelivery, buildIndexKey(task.ProjectID, task.ID))
		if err != nil || raw == nil {
			return DeliveryOutcome{}, err
		}
	}
	graph, _, err := readTaskGraph(db, task.ProjectID)
	if err != nil {
		return DeliveryOutcome{}, err
	}
	return inspectDeliveryGraph(db, task, graph)
}

func inspectDeliveryGraph(db recordGetter, task Task, graph taskGraph) (DeliveryOutcome, error) {
	if task.halted() {
		return DeliveryOutcome{}, nil
	}
	key := buildIndexKey(task.ProjectID, task.ID)
	children := deliveryChildren(graph, task.ID)
	if len(children) != 0 {
		receipt, err := deliveryRecord[aggregateReceipt](db, aggregateDelivery, key)
		if err != nil || !slices.Equal(receipt.Children, children) || receipt.Decision != task.DecisionVersion || !validInboxTime(receipt.ObservedAt) {
			return DeliveryOutcome{}, err
		}
		ok, err := deliveredChildren(db, task.ProjectID, graph, children)
		if !ok || err != nil {
			return DeliveryOutcome{}, err
		}
		return DeliveryOutcome{State: DeliveryDeployed, Aggregate: true, ObservedAt: receipt.ObservedAt}, nil
	}
	prior, err := readDeliveryIndex(db, deliveryLatest, key)
	if err != nil || prior.ID == "" {
		return DeliveryOutcome{}, err
	}
	subject, err := readDeliverySubject(db, task, prior.Subject.Pull)
	if err != nil || subject == (DeliverySubject{}) {
		return DeliveryOutcome{}, err
	}
	outcome, err := readLeafDelivery(db, subject)
	if err != nil || outcome.State != "" {
		return outcome, err
	}
	if prior.Subject != subject || prior.Lifecycle == "prepared" || prior.Lifecycle == "launching" {
		return DeliveryOutcome{State: DeliveryPending}, nil
	}
	outcome.State, outcome.Attempt, outcome.Reason = DeliveryUnknown, prior.ID, prior.Reason
	if prior.Result != nil {
		if prior.Reason == "" && prior.Result.State != DeliveryDeployed {
			outcome.State = prior.Result.State
		}
		outcome.Revision = prior.Result.Revision
		if len(prior.Result.Evidence) != 0 {
			outcome.Evidence = prior.Result.Evidence[0]
		}
	}
	return outcome, nil
}

func deliveredChildren(db recordGetter, owner project.ID, graph taskGraph, children []TaskID) (bool, error) {
	for _, id := range children {
		child, _, err := readTask(db, owner, id)
		if err != nil {
			return false, err
		}
		outcome, err := inspectDeliveryGraph(db, child, graph)
		if err != nil || outcome.State != DeliveryDeployed {
			return false, err
		}
	}
	return true, nil
}

func (l *Local) FinishDelivery(expected DeliveryAttempt, stopped bool, reason string, result *DeliveryResult) error {
	noticeID := InboxID(newID())
	return l.db.WriteFromView(func(view store.RecordView) ([]store.Change, []store.NewEvent, error) {
		owner, key := expected.Subject.Owner, buildIndexKey(expected.Subject.Owner, expected.Subject.Task)
		run, err := readDeliveryIndex(view, deliveryActive, string(owner))
		if err != nil {
			return nil, nil, err
		}
		if run.ID != expected.ID || run.Lifecycle != "prepared" && run.Lifecycle != "launching" ||
			!stopped && run.Lifecycle != "launching" || result != nil && (run.Lifecycle != "launching" || !result.valid()) {
			return nil, nil, ErrConflict
		}
		at, err := l.executionMutationTime(run.StartedAt)
		if err != nil {
			return nil, nil, err
		}
		run.FinishedAt, run.Reason = at, reason
		if !stopped {
			run.Lifecycle = "uncertain"
			changes, events, err := deliveryAttemptBatch(run)
			return appendDeliveryNotice(view, noticeID, run, changes, events, err)
		}
		count, err := readProbeCount(view)
		if err != nil || count == 0 {
			return nil, nil, store.ErrCorrupt
		}
		run.StopProof = "child-reaped-group-absent"
		if run.Lifecycle == "prepared" || reason == "spawn-failed" || reason == "launch-journal-unavailable" {
			run.StopProof = "never-started"
		}
		run.Lifecycle, run.Result = "finished", result
		var fact deploymentFact
		var publish, current bool
		if reason == "" && result != nil && result.State == DeliveryDeployed {
			fact, publish, current, err = confirmedDelivery(view, &run)
			if err != nil {
				return nil, nil, err
			}
		}
		changes, events, err := deliveryAttemptBatch(run, probeCountChange(count-1),
			store.Change{Namespace: deliveryActive, Key: string(owner), Delete: true})
		if publish {
			change, event := deliveryWrite(deploymentFacts, deploymentKey(owner, fact.ID), fact)
			changes, events = append(changes, change), append(events, event)
		}
		if current {
			prior, loadErr := readLeafDelivery(view, run.Subject)
			if loadErr != nil {
				return nil, nil, loadErr
			}
			if prior.State != DeliveryDeployed {
				receipt := deliveryReceipt{Subject: run.Subject, Attempt: run.ID, DeploymentID: fact.ID, ObservedAt: at}
				change, event := deliveryWrite(taskDelivery, key, receipt)
				changes, events = append(changes, change), append(events, event)
			}
			return aggregateAncestors(view, run.Subject, at, changes, events)
		}
		return appendDeliveryNotice(view, noticeID, run, changes, events, err)
	})
}

func confirmedDelivery(view store.RecordView, run *DeliveryAttempt) (deploymentFact, bool, bool, error) {
	r := run.Result
	if r.Revision != run.Subject.MergedRevision {
		run.Reason = "different-revision-inclusion-unverified"
		return deploymentFact{}, false, false, nil
	}
	candidate, err := historicalDeliveryCandidate(view, *run)
	if err != nil {
		return deploymentFact{}, false, false, err
	}
	if !r.confirmsScope(candidate.Services, candidate.Environments) {
		run.Reason = "deployment-scope-incomplete"
		return deploymentFact{}, false, false, nil
	}
	if !r.confirmsGaps(candidate) {
		run.Reason = "deployment-gaps-unresolved"
		return deploymentFact{}, false, false, nil
	}
	fact, err := readDeployment(view, run.Subject.Owner, r.DeploymentID)
	if err != nil {
		return fact, false, false, err
	}
	previous := fact
	if fact == (deploymentFact{}) {
		fact = deploymentFact{Owner: run.Subject.Owner, ID: r.DeploymentID, Revision: r.Revision, ObservedAt: run.FinishedAt}
	}
	if fact.Revision != r.Revision || !r.ActualAt.IsZero() && (r.ActualAt.After(fact.ObservedAt) ||
		!fact.ActualAt.IsZero() && !r.ActualAt.Equal(fact.ActualAt)) {
		run.Reason = "conflicting-deployment-metadata"
		return fact, false, false, nil
	}
	if fact.ActualAt.IsZero() {
		fact.ActualAt = r.ActualAt
	}
	current, err := deliveryAuthority(view, *run)
	if !current {
		run.Reason = "authority-changed"
	}
	return fact, fact != previous, current, err
}

func historicalDeliveryCandidate(db recordGetter, run DeliveryAttempt) (ProbeCandidate, error) {
	owner, expected := run.Subject.Owner, run.Version
	version, source, err := readProbeVersionRun(db, owner, strconv.FormatUint(expected.Version, 10))
	if err != nil || version == nil || *version != expected || deliveryScriptSHA(source.Candidate.Script) != run.ScriptSHA {
		return ProbeCandidate{}, store.ErrCorrupt
	}
	byRun, err := readProbeVersion(db, owner, string(expected.RunID))
	if err != nil || byRun == nil || *byRun != expected {
		return ProbeCandidate{}, store.ErrCorrupt
	}
	return *source.Candidate, nil
}

func appendDeliveryNotice(view store.RecordView, id InboxID, run DeliveryAttempt, changes []store.Change, events []store.NewEvent, err error) ([]store.Change, []store.NewEvent, error) {
	if err != nil {
		return nil, nil, err
	}
	reason := run.Reason
	if reason == "" && run.Result != nil && (run.Result.State == DeliveryUnknown || run.Result.State == DeliveryFailed) {
		reason = string(run.Result.State)
	}
	if reason == "" || reason == "authority-changed" {
		return changes, events, nil
	}
	owner, task := run.Subject.Owner, run.Subject.Task
	key := buildIndexKey(owner, task) + "/" + reason
	raw, err := view.Get("deployment.notices", key)
	if err != nil || raw != nil {
		return changes, events, err
	}
	at := run.FinishedAt
	entry := InboxEntry{ID: id, ProjectID: owner, Revision: 1, CreatedAt: at, UpdatedAt: at,
		InboxDraft: InboxDraft{Kind: InboxIntegrationFailure, TaskID: task,
			Message:    "Deployment observation did not establish delivery (" + reason + ").",
			ActionHint: "Review the accepted deployment probe, its provider access, and the task delivery evidence. Uncertain process ownership requires operator investigation.",
			Provenance: Provenance{Source: SourceUnknown, Author: "Shipit deployment observer", Reference: string(run.ID)}}}
	change, event, err := inboxWrite(entry, "inbox.created")
	return append(changes, change, store.Change{Namespace: "deployment.notices", Key: key, Value: []byte(entry.ID)}), append(events, event), err
}

func aggregateAncestors(view recordGetter, subject DeliverySubject, at time.Time, changes []store.Change, events []store.NewEvent) ([]store.Change, []store.NewEvent, error) {
	owner := subject.Owner
	graph, _, err := readTaskGraph(view, owner)
	if err != nil {
		return nil, nil, err
	}
	db := deliveryGetter(func(namespace, key string) ([]byte, error) {
		for _, change := range changes {
			if change.Namespace == namespace && change.Key == key {
				return change.Value, nil
			}
		}
		return view.Get(namespace, key)
	})
	for id := graph.Parents[subject.Task]; id != ""; id = graph.Parents[id] {
		parent, _, err := readTask(db, owner, id)
		if err != nil {
			return nil, nil, err
		}
		current, err := inspectDeliveryGraph(db, parent, graph)
		if err != nil {
			return nil, nil, err
		}
		if parent.halted() {
			break
		}
		if current.State == DeliveryDeployed {
			continue
		}
		children := deliveryChildren(graph, id)
		ok, err := deliveredChildren(db, owner, graph, children)
		if !ok || err != nil {
			return changes, events, err
		}
		receipt := aggregateReceipt{Decision: parent.DecisionVersion, Children: children, ObservedAt: at}
		change, event := deliveryWrite(aggregateDelivery, buildIndexKey(owner, id), receipt)
		event.Data, _ = json.Marshal(scopedAggregateReceipt{Owner: owner, Task: id, aggregateReceipt: receipt})
		changes, events = append(changes, change), append(events, event)
	}
	return changes, events, nil
}
