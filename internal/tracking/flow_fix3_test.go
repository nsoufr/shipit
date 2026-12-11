package tracking

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
)

func TestBackgroundAutopilotInitializationKeepsCommandsValid(t *testing.T) {
	for _, command := range []string{"create", "update project", "enable execution", "create inbox", "acknowledge inbox", "resolve inbox"} {
		t.Run(command, func(t *testing.T) {
			local, db := backendFixture(t)
			p := createProject(t, local, projectID(1))
			entry := createInbox(t, local, p.ID, newInboxDraft())
			view := FlowView{ProjectID: p.ID, Definition: flow.Definition{
				Phases: []flow.Phase{{Name: "intake", Autopilot: &flow.Autopilot{Skill: "inspect", Default: "on"},
					Skills: map[string]string{"inspect": "SKILL.md"}}},
				Done: "intake",
			}}
			view.Definition.Phases[0].Autopilot.Harness = "codex"
			commandLocal := NewLocal(db, func() time.Time {
				observed, err := local.ObserveAutopilots(t.Context(), view, "", 0)
				require(t, err)
				assertEqual(t, observed.Autopilots["intake"], AutopilotState{Enabled: true, Revision: 1})
				return fixtureTime
			})
			var err error
			switch command {
			case "create":
				var task Task
				task, err = commandLocal.CreateFlowTask(view, NewTask{Title: "Interrupted phase skill"})
				if err == nil {
					assertEqual(t, task.Phase, Phase("intake"))
				}
			case "update project":
				_, err = commandLocal.UpdateProject(p.ID, p.Revision, ProjectDraft{Name: "Updated project"})
			case "enable execution":
				_, err = commandLocal.EnableProjectExecution(p.ID, 0, "operator")
			case "create inbox":
				_, err = commandLocal.CreateInboxEntry(p.ID, newInboxDraft())
			case "acknowledge inbox":
				_, err = commandLocal.AcknowledgeInboxEntry(p.ID, entry.ID, entry.Revision, "operator")
			case "resolve inbox":
				_, err = commandLocal.ResolveInboxEntry(p.ID, entry.ID, entry.Revision,
					InboxResolutionInput{Actor: "operator", Disposition: InboxDismissed})
			}
			require(t, err)
		})
	}
}

func TestBackgroundFlowPauseKeepsPlacementCommandsValid(t *testing.T) {
	for _, command := range []string{"create", "move", "report"} {
		t.Run(command, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := createProject(t, local, projectID(1)).ID
			task := createTask(t, local, owner)
			dir := t.TempDir()
			require(t, os.WriteFile(filepath.Join(dir, flow.RepositoryFile), []byte(`{"phases":[{"name":"intake"}],"done":"intake"}`), 0600))
			manifest, err := flow.ReadRepository(dir)
			require(t, err)
			base := FlowView{ProjectID: owner, Definition: flow.Default(), Repository: manifest}
			view, err := local.ReviewFlow(base, manifest, manifest.Digest)
			require(t, err)
			commandLocal := NewLocal(db, func() time.Time {
				paused, err := local.ReviewFlow(view, nil, "")
				require(t, err)
				assertEqual(t, paused.Paused, manifest.Definition.Names())
				return fixtureTime
			})
			switch command {
			case "create":
				_, err = commandLocal.CreateFlowTask(base, NewTask{Title: "Intake during repository pause"})
			case "move", "report":
				_, err = commandLocal.UpdateCard(base, task.ID, task.Revision, CardUpdate{
					Phase: Phase(manifest.Definition.Done), Status: StatusComplete, Actor: "operator", Summary: "Placement during repository pause",
				}, command == "report")
			}
			require(t, err)
		})
	}
}

func TestBackgroundRunExitKeepsInboxCommandsValid(t *testing.T) {
	for _, command := range []string{"create", "acknowledge", "resolve"} {
		t.Run(command, func(t *testing.T) {
			local, db := backendFixture(t)
			owner := createProject(t, local, projectID(1)).ID
			task, err := local.CreateFlowTask(FlowView{ProjectID: owner, Definition: flow.Default()}, NewTask{Title: "Card with a run"})
			require(t, err)
			draft := newInboxDraft()
			draft.TaskID = task.ID
			entry := createInbox(t, local, owner, draft)
			commandLocal := NewLocal(db, func() time.Time {
				require(t, local.FinishCardRun(owner, task.ID, RunID("run_0123456789abcdef0123456789abcdef"), task.Revision, true))
				return fixtureTime
			})
			switch command {
			case "create":
				_, err = commandLocal.CreateInboxEntry(owner, draft)
			case "acknowledge":
				_, err = commandLocal.AcknowledgeInboxEntry(owner, entry.ID, entry.Revision, "operator")
			case "resolve":
				_, err = commandLocal.ResolveInboxEntry(owner, entry.ID, entry.Revision,
					InboxResolutionInput{Actor: "operator", Disposition: InboxDismissed})
			}
			require(t, err)
			current, err := local.GetTask(owner, task.ID)
			require(t, err)
			assertEqual(t, current.Status, StatusFailed)
		})
	}
}

func TestBackgroundAutopilotInitializationKeepsRepositoryBindingValid(t *testing.T) {
	local, db := backendFixture(t)
	identity := onboardingGitSource(t, filepath.Join(t.TempDir(), "repo"))
	createProject(t, local, identity.ID)
	commandLocal := NewLocal(db, func() time.Time {
		definition := flow.Definition{Phases: []flow.Phase{{Name: "intake", Autopilot: &flow.Autopilot{}}}, Done: "intake"}
		_, err := local.ObserveAutopilots(t.Context(), FlowView{ProjectID: identity.ID, Definition: definition}, "", 0)
		require(t, err)
		return fixtureTime
	})
	_, err := commandLocal.EnsureProjectRepository(identity)
	require(t, err)
}
