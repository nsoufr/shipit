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

type deliveryProof struct {
	DeliveryOutcome
	environments []string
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
		return deliveryProof{}, inboxReferenceError(err)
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
		Evidence: run.Result.Evidence[0]}, environments: candidate.Environments}, nil
}

// inspectDelivery reads archived receipts by task identity. Current flow
// positions, PR links, and relationships never change what they recorded.
func inspectDelivery(db recordGetter, task Task) (DeliveryOutcome, error) {
	owner, id := task.ProjectID, task.ID
	key := buildIndexKey(owner, id)
	receipt, err := deliveryRecord[deliveryReceipt](db, taskDelivery, key)
	if err != nil {
		return DeliveryOutcome{}, err
	}
	if receipt != (deliveryReceipt{}) {
		if receipt.Subject.Owner != owner || receipt.Subject.Task != id {
			return DeliveryOutcome{}, store.ErrCorrupt
		}
		proof, err := readDeliveryReceipt(db, receipt)
		if err != nil || proof.State != "" {
			return proof.DeliveryOutcome, err
		}
	}
	aggregate, err := deliveryRecord[aggregateReceipt](db, aggregateDelivery, key)
	if err != nil {
		return DeliveryOutcome{}, err
	}
	if aggregate.Children != nil || !aggregate.ObservedAt.IsZero() || aggregate.Decision != 0 {
		if len(aggregate.Children) == 0 || !slices.IsSorted(aggregate.Children) || !validInboxTime(aggregate.ObservedAt) || aggregate.Decision > task.DecisionVersion {
			return DeliveryOutcome{}, store.ErrCorrupt
		}
		for i, child := range aggregate.Children {
			if child == id || i > 0 && child == aggregate.Children[i-1] {
				return DeliveryOutcome{}, store.ErrCorrupt
			}
			if _, _, err := readTask(db, owner, child); err != nil {
				return DeliveryOutcome{}, inboxReferenceError(err)
			}
		}
		return DeliveryOutcome{State: DeliveryDeployed, Aggregate: true, ObservedAt: aggregate.ObservedAt}, nil
	}
	prior, err := readLatestDelivery(db, key)
	if err != nil || prior.ID == "" {
		return DeliveryOutcome{}, err
	}
	if prior.Lifecycle == "prepared" || prior.Lifecycle == "launching" {
		return DeliveryOutcome{State: DeliveryPending}, nil
	}
	outcome := DeliveryOutcome{State: DeliveryUnknown, Attempt: prior.ID, Reason: prior.Reason}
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
