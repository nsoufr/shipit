package daemon

import (
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestCorrectionFlowCredentialOverSocket(t *testing.T) {
	f := newResourceFixture(t)
	own, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: "Assigned"})
	resourceOK(t, err)
	other, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: "Other"})
	resourceOK(t, err)
	client := serveNativeFixture(t, f, Config{})
	key, revoke := f.resources.flowCredentials.issue(flowGrant{role: flowAgent, owner: f.owner, task: own.ID})
	defer revoke()
	t.Setenv(FlowLeaseEnv, key)
	ctx := t.Context()
	_, err = client.GetTask(ctx, f.owner, own.ID)
	resourceOK(t, err)
	_, err = client.GetTask(ctx, f.owner, other.ID)
	resourceError(t, err, ErrFlowCredential)
	_, err = client.PauseProjectExecution(ctx, f.owner, 1, "agent")
	resourceError(t, err, ErrFlowCredential)
	_, err = client.ToggleAutopilot(ctx, f.owner, "backlog", 1)
	resourceError(t, err, ErrFlowCredential)
	_, err = client.Flow(ctx, f.owner, strings.Repeat("a", 64))
	resourceError(t, err, ErrFlowCredential)
	_, err = client.RunPhase(ctx, f.owner, "backlog", own.ID, "{}")
	resourceError(t, err, ErrFlowCredential)
	_, err = client.MoveCard(ctx, f.owner, own.ID, own.Revision, tracking.CardUpdate{Phase: "build", Status: tracking.StatusQueued, Actor: "fixture"})
	resourceOK(t, err)
	revoke()
	_, err = client.GetTask(ctx, f.owner, own.ID)
	resourceError(t, err, ErrFlowCredential)
}

func TestCorrectionCredentialRoleSubjects(t *testing.T) {
	var credentials flowCredentials
	owner := project.ID(strings.Repeat("a", 64))
	task := tracking.TaskID(strings.Repeat("b", 32))
	script, endScript := credentials.issue(flowGrant{role: flowScript, owner: owner, phase: "intake"})
	defer endScript()
	watcher, endWatcher := credentials.issue(flowGrant{role: flowWatcher, owner: owner, task: task})
	defer endWatcher()
	agent, endAgent := credentials.issue(flowGrant{role: flowAgent, owner: owner, run: tracking.RunID("run_" + strings.Repeat("c", 32))})
	defer endAgent()
	for _, c := range []struct {
		key, method, extra string
		allowed            bool
	}{
		{script, phaseRunMethod, `,"phase":"intake"`, true},
		{script, phaseRunMethod, `,"phase":"ship"`, false},
		{script, cardMove, `,"task_id":"` + string(task) + `"`, false},
		{watcher, cardReport, `,"task_id":"` + string(task) + `"`, true},
		{watcher, cardReport, `,"task_id":"` + string(task) + `","run_id":"run_` + strings.Repeat("d", 32) + `"`, false},
		{watcher, inboxCreate, "", false},
		{agent, taskCreate, "", true},
		{agent, inboxCreate, "", true},
		{agent, inboxCreate, `,"project_id":"` + strings.Repeat("d", 64) + `"`, false},
	} {
		r := request{Method: c.method, Credential: c.key, Params: []byte(`{"project_id":"` + string(owner) + `"` + c.extra + `}`)}
		if got := credentials.allows(&r); got != c.allowed {
			t.Errorf("%s permitted=%t, want %t", c.method, got, c.allowed)
		}
	}
}
