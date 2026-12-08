package main

import (
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/daemon"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestQARecoveryDecisionCLI(t *testing.T) {
	f, listener := newCLIFixture(t).withPeer(t, "qa-recovery")
	repo := scm.Repository{ID: 7, Owner: "fixture", Name: "qa"}
	head, oldBase, newBase := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	old := tracking.QAPullSubject{ID: 11, Pull: scm.PullRequest{Repository: repo, Number: 1},
		Head: scm.PublicationRevision{Repository: repo, Branch: "contributor", SHA: head},
		Base: scm.PublicationRevision{Repository: repo, Branch: "main", SHA: oldBase}}
	current := old
	current.Base.SHA = newBase
	proof := tracking.QABaseRecovery{Previous: old, Current: current, Baseline: tracking.QAStageRef{
		Run: tracking.RunID("run_" + strings.Repeat("a", 32)), Report: tracking.InboxArtifactRef{ID: tracking.ArtifactID(strings.Repeat("b", 32)), Version: 1}}}
	now := time.Date(2026, 12, 7, 16, 0, 0, 0, time.UTC)
	task := tracking.Task{
		ID: tracking.TaskID(strings.Repeat("d", 32)), ProjectID: project.ID(strings.Repeat("e", 64)),
		Title: "External QA", Priority: tracking.P4, Phase: tracking.PhaseQA, Status: tracking.StatusQueued,
		ExternalReview: true, Revision: 4, DecisionVersion: 1, CreatedAt: now, UpdatedAt: now,
		PR: tracking.PRRevision{Identity: "fixture/qa#1", Revision: head},
	}
	decision := tracking.HumanDecision{
		ProjectID: task.ProjectID, TaskID: task.ID, Action: tracking.RetryQA, Actor: "Operator",
		Version: 1, ReviewedRevision: 3, PR: task.PR, RecordedAt: now, QABaseRecovery: &proof,
	}
	reply := func(d tracking.HumanDecision) func(*net.UnixConn, requestFrame) error {
		return func(conn *net.UnixConn, req requestFrame) error {
			if req.Method != "decision.record" || req.Params["revision"] != float64(2) || req.Params["action"] != "retry_qa" ||
				req.Params["qa_base_recovery"] != nil {
				return fmt.Errorf("unexpected recovery request: %s", req.raw)
			}
			return json.NewEncoder(conn).Encode(map[string]any{"version": 1, "result": daemon.DecisionReceipt{Task: task, Decision: d}})
		}
	}
	bogus := decision
	bogus.QABaseRecovery = nil
	done := servePeer(t, listener, reply(decision), reply(decision), reply(bogus))
	args := []string{"task", "decision", "retry-qa", "--project-id", string(task.ProjectID), "--task-id", string(task.ID),
		"--revision", "2", "--actor", decision.Actor, "--pr-id", task.PR.Identity, "--pr-head", head}
	result := successJSON[daemon.DecisionReceipt](t, f, args...)
	if result.Task.Revision != 4 || result.Decision.QABaseRecovery == nil || *result.Decision.QABaseRecovery != proof {
		t.Fatalf("lost the exact compound recovery receipt: %+v", result)
	}
	human := f.call(t, args...)
	if human.code != 0 || !strings.Contains(human.out, oldBase) || !strings.Contains(human.out, newBase) ||
		!strings.Contains(human.out, "A fresh QA baseline is queued.") {
		t.Fatalf("unexpected CLI recovery receipt: %+v", human)
	}
	rejected := f.call(t, append([]string{"--json"}, args...)...)
	if rejected.code == 0 {
		t.Fatalf("CLI accepted an unproven two-revision decision: %+v", rejected)
	}
	done()
}
