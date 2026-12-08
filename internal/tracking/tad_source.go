package tracking

import (
	json "encoding/json/v2"
	"errors"
	"strings"

	"github.com/contribyard/shipit/internal/store"
)

func readTADSource(db recordGetter, task Task) (TADSource, error) {
	if task.ExternalReview {
		return readTADExternalSource(db, task)
	}
	if task.Plan == (PlanVersion{}) {
		return TADSource{}, nil
	}
	// The release selects a specific version. Unreleased amendments can
	// advance the artifact head without changing that authority.
	if _, err := readCommittedPlan(db, task, task.Plan); err != nil {
		return TADSource{}, err
	}
	for version := task.DecisionVersion; version > 0; version-- {
		decision, err := readDecision(db, task, version)
		if err != nil {
			return TADSource{}, err
		}
		if decision.Action == Release && decision.Plan == task.Plan {
			return TADSource{ReleasePlan: task.Plan, ReleaseDecision: version}, nil
		}
	}
	return TADSource{}, store.ErrCorrupt
}

func readTADExternalSource(db recordGetter, task Task) (TADSource, error) {
	var source TADSource
	baseline, err := readLatestQABaseline(db, task.ProjectID, task.ID)
	if err != nil {
		return source, err
	}
	if baseline.matches(task) && baseline.Outcome != QABaselineSuperseded && baseline.Report.ID != "" {
		report, _, err := readArtifactVersion(db, task.ProjectID, task.ID, baseline.Report.ID, baseline.Report.Version)
		if err != nil {
			return source, inboxReferenceError(err)
		}
		if report.Size > 0 {
			if err := checkTerminalQAStage(db, baseline); err != nil {
				return source, inboxReferenceError(err)
			}
			source.QARun, source.QAReport = baseline.RunID, baseline.Report
		}
	}
	_, number, found := strings.Cut(task.PR.Identity, "#")
	if !found {
		return source, nil
	}
	link, _, err := read(db, intakeNamespace(task.ProjectID), number, decodeIntakeLink)
	if errors.Is(err, ErrNotFound) || err == nil && (link.Task != task.ID ||
		(BuildPull{Number: link.Pull.Number}).Revision(link.Pull.Repository).Identity != task.PR.Identity ||
		link.Snapshot == "") {
		return source, nil
	}
	if err != nil {
		return source, err
	}
	// Select the same reviewed snapshot that QA uses. The immutable original
	// supplies a full repository/head/base identity when QA has no run yet.
	original, err := readLinkedIntakeSource(db, task.ProjectID, link, link.Snapshot)
	if err != nil {
		return source, err
	}
	subject := original.Subject
	if baseline.matches(task) {
		subject = baseline.Subject
	}
	snapshot, _, err := externalReviewSource(db, task, subject)
	if err != nil || snapshot == nil || snapshot.Subject.revision() != task.PR {
		return source, err
	}
	if source.QARun != "" && snapshot.Subject != baseline.Subject {
		source.QARun, source.QAReport = "", InboxArtifactRef{}
	}
	source.PRSource = snapshot.ID
	return source, nil
}

func readTADDelivery(view recordGetter, task Task) (deliveryReceipt, deliveryProof, error) {
	row, _, err := read(view, taskDelivery, buildIndexKey(task.ProjectID, task.ID),
		func(_ string, _ string, raw []byte) (deliveryReceipt, error) {
			var r deliveryReceipt
			if json.Unmarshal(raw, &r, inboxDecodeOptions) != nil || r.Subject.Owner != task.ProjectID ||
				r.Subject.Task != task.ID || !r.Subject.valid() {
				return deliveryReceipt{}, store.ErrCorrupt
			}
			return r, nil
		})
	if errors.Is(err, ErrNotFound) {
		return row, deliveryProof{}, nil
	}
	if err != nil {
		return row, deliveryProof{}, err
	}
	actual, err := readDeliverySubject(view, task, row.Subject.Pull)
	if err != nil || actual != row.Subject {
		return row, deliveryProof{}, err
	}
	graph, _, err := readTaskGraph(view, task.ProjectID)
	if err != nil || len(deliveryChildren(graph, task.ID)) != 0 {
		return row, deliveryProof{}, err
	}
	outcome, err := readDeliveryReceipt(view, row)
	return row, outcome, err
}
