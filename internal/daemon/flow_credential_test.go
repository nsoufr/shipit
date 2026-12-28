package daemon

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestCorrectionFlowCredentialOverSocket(t *testing.T) {
	f := newResourceFixture(t)
	own, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: "Assigned"})
	resourceOK(t, err)
	other, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: "Other"})
	resourceOK(t, err)
	client := serveFixture(t, f, Config{})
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
	_, err = client.OpenRunSession(ctx, RunSessionRequest{f.owner, own.ID, tracking.RunID("run_" + strings.Repeat("c", 32)), own.Revision})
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

func TestFlowCredentialCardEvidenceOverSocket(t *testing.T) {
	f := newResourceFixture(t)
	_, err := f.local.CreateProject(projectTwo, tracking.ProjectDraft{Name: "Foreign project"})
	resourceOK(t, err)
	artifacts, err := tracking.OpenArtifacts(f.local, f.data)
	resourceOK(t, err)
	const body = "Pinned plan bytes\n"
	type cardEvidence struct {
		task     tracking.Task
		artifact tracking.ArtifactVersion
		decision tracking.HumanDecision
		comment  tracking.Comment
	}
	seed := func(owner project.ID, title string) cardEvidence {
		task, err := f.local.CreateFlowTask(tracking.FlowView{ProjectID: owner, Definition: flow.Default()}, tracking.NewTask{Title: title})
		resourceOK(t, err)
		artifact, err := artifacts.CreateArtifact(owner, task.ID, tracking.ArtifactDraft{Title: title}, strings.NewReader(body))
		resourceOK(t, err)
		comment, err := f.local.AddComment(owner, task.ID, tracking.CommentDraft{Body: title})
		resourceOK(t, err)
		decision := tracking.HumanDecision{ProjectID: owner, TaskID: task.ID, Version: 1, ReviewedRevision: task.Revision,
			Action: tracking.Release, Plan: tracking.PlanVersion{ArtifactID: artifact.ID, Version: artifact.Version},
			Actor: "operator", RecordedAt: task.UpdatedAt}
		task.Revision++
		task.DecisionVersion = decision.Version
		taskRow, err := json.Marshal(task)
		resourceOK(t, err)
		decisionRow, err := json.Marshal(decision)
		resourceOK(t, err)
		resourceOK(t, f.db.Write([]store.Change{
			{Namespace: "tracking.tasks." + string(owner), Key: string(task.ID), Value: taskRow},
			{Namespace: "tracking.decisions." + string(owner) + "." + string(task.ID), Key: "0000000000000001", Value: decisionRow},
		}, []store.NewEvent{{Namespace: "historical-fixture"}}))
		return cardEvidence{task, artifact, decision, comment}
	}
	own, other, foreign := seed(f.owner, "Assigned"), seed(f.owner, "Other card"), seed(projectTwo, "Foreign card")
	client := serveFixture(t, f, Config{DataDir: f.data})
	ctx := t.Context()
	_, err = client.AddComment(ctx, f.owner, other.task.ID, tracking.CommentDraft{Body: "Second comment on other card"})
	resourceOK(t, err)
	first, err := client.ListComments(ctx, f.owner, other.task.ID, tracking.PageRequest{Limit: 1})
	resourceOK(t, err)
	if first.NextCursor == "" {
		t.Fatal("other card fixture needs a continuation cursor")
	}
	next, err := client.ListComments(ctx, f.owner, other.task.ID, tracking.PageRequest{Cursor: first.NextCursor})
	resourceOK(t, err)
	if len(next.Items) != 1 || next.Items[0].ID == first.Items[0].ID {
		t.Fatalf("cursor did not advance the other card's comment list: %+v", next)
	}
	page := tracking.PageRequest{}
	checks := []struct {
		name string
		read func(cardEvidence) (any, error)
		want any
	}{
		{"artifact get", func(e cardEvidence) (any, error) {
			return client.GetArtifactVersion(ctx, e.task.ProjectID, e.task.ID, e.artifact.ID, 1)
		}, own.artifact},
		{"artifact list", func(e cardEvidence) (any, error) {
			return client.ListArtifacts(ctx, e.task.ProjectID, e.task.ID, page)
		}, tracking.Page[tracking.ArtifactVersion]{Items: []tracking.ArtifactVersion{own.artifact}}},
		{"artifact versions", func(e cardEvidence) (any, error) {
			return client.ListArtifactVersions(ctx, e.task.ProjectID, e.task.ID, e.artifact.ID, page)
		}, tracking.Page[tracking.ArtifactVersion]{Items: []tracking.ArtifactVersion{own.artifact}}},
		{"artifact export", func(e cardEvidence) (any, error) {
			var out bytes.Buffer
			_, err := client.ExportArtifact(ctx, e.task.ProjectID, e.task.ID, e.artifact.ID, 1, &out)
			return out.String(), err
		}, body},
		{"decision get", func(e cardEvidence) (any, error) {
			return client.GetTaskDecision(ctx, e.task.ProjectID, e.task.ID, 1)
		}, own.decision},
		{"decision list", func(e cardEvidence) (any, error) {
			return client.ListTaskDecisions(ctx, e.task.ProjectID, e.task.ID, page)
		}, tracking.Page[tracking.HumanDecision]{Items: []tracking.HumanDecision{own.decision}}},
		{"comment get", func(e cardEvidence) (any, error) {
			return client.GetComment(ctx, e.task.ProjectID, e.task.ID, e.comment.ID)
		}, own.comment},
		{"comment list", func(e cardEvidence) (any, error) {
			return client.ListComments(ctx, e.task.ProjectID, e.task.ID, page)
		}, tracking.Page[tracking.Comment]{Items: []tracking.Comment{own.comment}}},
	}
	for _, role := range []struct {
		name  string
		grant flowGrant
	}{
		{"agent", flowGrant{role: flowAgent, owner: f.owner, task: own.task.ID}},
		{"watcher", flowGrant{role: flowWatcher, owner: f.owner, task: own.task.ID}},
		{"script", flowGrant{role: flowScript, owner: f.owner, phase: "backlog"}},
		{"cardless agent", flowGrant{role: flowAgent, owner: f.owner}},
	} {
		t.Run(role.name, func(t *testing.T) {
			key, revoke := f.resources.flowCredentials.issue(role.grant)
			defer revoke()
			t.Setenv(FlowLeaseEnv, key)
			for _, check := range checks {
				t.Run(check.name, func(t *testing.T) {
					got, err := check.read(own)
					if role.grant.task != "" {
						resourceOK(t, err)
						if !reflect.DeepEqual(got, check.want) {
							t.Fatalf("got %+v, want %+v", got, check.want)
						}
					} else {
						resourceError(t, err, ErrFlowCredential)
					}
					_, err = check.read(other)
					resourceError(t, err, ErrFlowCredential)
					_, err = check.read(foreign)
					resourceError(t, err, ErrFlowCredential)
				})
			}
			if role.grant.task == "" {
				return
			}
			_, err := client.GetArtifactVersion(ctx, f.owner, own.task.ID, other.artifact.ID, 1)
			resourceError(t, err, tracking.ErrNotFound)
			comment, err := client.GetComment(ctx, f.owner, own.task.ID, other.comment.ID)
			resourceError(t, err, tracking.ErrNotFound)
			if comment.ID != "" {
				t.Fatalf("cross-card comment returned data: %+v", comment)
			}
			versions, err := client.ListArtifactVersions(ctx, f.owner, own.task.ID, other.artifact.ID, page)
			resourceError(t, err, tracking.ErrNotFound)
			if len(versions.Items) != 0 || versions.NextCursor != "" {
				t.Fatalf("cross-card artifact versions returned data: %+v", versions)
			}
			comments, err := client.ListComments(ctx, f.owner, own.task.ID, tracking.PageRequest{Cursor: first.NextCursor})
			resourceError(t, err, tracking.ErrInvalid)
			if len(comments.Items) != 0 || comments.NextCursor != "" {
				t.Fatalf("cross-card cursor returned data: %+v", comments)
			}
			var out bytes.Buffer
			_, err = client.ExportArtifact(ctx, f.owner, own.task.ID, other.artifact.ID, 1, &out)
			resourceError(t, err, tracking.ErrNotFound)
			if out.Len() != 0 {
				t.Fatal("other card's artifact was streamed")
			}
			_, err = client.AddComment(ctx, f.owner, own.task.ID, tracking.CommentDraft{Body: "grant cannot write evidence"})
			resourceError(t, err, ErrFlowCredential)
		})
	}
}
