package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

const runPR = "https://github.com/example/widgets/pull/42"

// liveRun is a Build card whose daemon run is live, served over a socket.
type liveRun struct {
	*resourceFixture
	view   tracking.FlowView
	client Client
	task   tracking.Task
	run    tracking.Run
	launch tracking.HarnessLaunch
}

func newLiveRun(t *testing.T, interactive bool) *liveRun {
	t.Helper()
	l := &liveRun{resourceFixture: newResourceFixture(t)}
	tree, err := project.DiscoverWorktree(t.Context(), l.repo)
	resourceOK(t, err)
	_, err = l.local.EnsureProjectRepository(tree.Identity)
	resourceOK(t, err)
	configFile := filepath.Join(t.TempDir(), "config.json")
	resourceOK(t, os.WriteFile(filepath.Join(filepath.Dir(configFile), "SKILL.md"),
		[]byte("---\nname: delegate\ndescription: Synthetic skill\n---\nBuild.\n"), 0600))
	resourceOK(t, os.WriteFile(configFile, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[
		{"name":"build","skills":{"delegate":"SKILL.md"},"autopilot":{"skill":"delegate","harness":"codex","retries":2}},
		{"name":"qa"},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, l.owner)), 0600))
	l.resources.configFile = configFile
	l.view, err = resolveFlow(t.Context(), l.local, configFile, l.owner, "")
	resourceOK(t, err)
	l.task, err = l.local.CreateFlowTask(l.view, tracking.NewTask{Title: "Build it", OriginalReport: "The report", Priority: tracking.P2, Labels: []string{"api", "ui"}})
	resourceOK(t, err)
	claim, _, err := l.local.TriggerAutopilot(l.view, "build", l.task.ID, l.task.Revision, "fixture")
	resourceOK(t, err)
	l.run, err = l.local.BindRun(l.owner, claim.ID, claim.Revision)
	resourceOK(t, err)
	_, err = l.resources.Acquire(t.Context(), l.owner, l.run.ID, l.repo, l.commit, nil)
	resourceOK(t, err)
	bundle, err := l.local.GetRunResources(l.owner, l.run.ID)
	resourceOK(t, err)
	if interactive {
		l.launch, err = l.local.RecordInteractiveLaunch(l.owner, l.run.ID, l.run.Revision, bundle.Revision)
	} else {
		_, l.launch, err = l.local.RecordHarnessLaunch(l.owner, l.run.ID, l.run.Revision, bundle.Revision, "codex", nil)
	}
	resourceOK(t, err)
	l.client = serveNativeFixture(t, l.resourceFixture, Config{ConfigFile: configFile})
	return l
}

// started confirms an interactive launch and rereads the running card.
func (l *liveRun) started(t *testing.T) *liveRun {
	t.Helper()
	if l.launch.Run().Interactive {
		resourceOK(t, l.local.ConfirmInteractiveLaunch(l.launch))
	}
	if l.task = l.current(t); l.task.Status != tracking.StatusRunning {
		t.Fatalf("the card is not running: %+v", l.task)
	}
	return l
}

func (l *liveRun) current(t *testing.T) tracking.Task {
	t.Helper()
	task, err := l.local.GetTask(l.owner, l.task.ID)
	resourceOK(t, err)
	return task
}

// lease makes the client's next requests carry a credential with this grant.
func (l *liveRun) lease(t *testing.T, grant flowGrant) string {
	t.Helper()
	key, revoke := l.resources.flowCredentials.issue(grant)
	t.Cleanup(revoke)
	t.Setenv(FlowLeaseEnv, key)
	return key
}

func (l *liveRun) grant() flowGrant {
	return flowGrant{role: flowAgent, owner: l.owner, task: l.task.ID, run: l.run.ID}
}

// linkDraft is the complete draft the CLI sends for --pr-url alone.
func linkDraft(task tracking.Task, url string) tracking.TaskDraft {
	return tracking.TaskDraft{PRURL: &url, Title: task.Title, Description: task.Description, Priority: task.Priority, Labels: slices.Clone(task.Labels)}
}

func (l *liveRun) link(t *testing.T, task tracking.Task, url string) (tracking.Task, error) {
	t.Helper()
	return l.client.UpdateTask(t.Context(), l.owner, task.ID, task.Revision, linkDraft(task, url))
}

func (l *liveRun) move(t *testing.T, phase tracking.Phase, status tracking.Status) tracking.Task {
	t.Helper()
	task := l.current(t)
	receipt, err := l.local.UpdateCard(l.view, task.ID, task.Revision, tracking.CardUpdate{Phase: phase, Status: status, Actor: "operator"}, false)
	resourceOK(t, err)
	return receipt.Task
}

func (l *liveRun) report(t *testing.T, input tracking.CardUpdate) (tracking.CardReceipt, error) {
	t.Helper()
	input.Actor, input.Summary = "shipit-delegate", "Reported by the run"
	return l.client.ReportCard(t.Context(), l.owner, l.task.ID, l.current(t).Revision, input)
}

func (l *liveRun) audits(t *testing.T) []tracking.AuditEvent {
	t.Helper()
	rows, err := l.db.Events(0, 100)
	resourceOK(t, err)
	var audits []tracking.AuditEvent
	for _, row := range rows {
		if row.Namespace == "tracking" {
			var event tracking.AuditEvent
			resourceOK(t, json.Unmarshal(row.Data, &event))
			audits = append(audits, event)
		}
	}
	return audits
}

func eachLaunch(t *testing.T, check func(*testing.T, *liveRun)) {
	t.Helper()
	for name, interactive := range map[string]bool{"interactive": true, "headless": false} {
		t.Run(name, func(t *testing.T) { check(t, newLiveRun(t, interactive).started(t)) })
	}
}

func crashed() tracking.HarnessCompletion {
	code := 1
	return tracking.HarnessCompletion{Outcome: tracking.HarnessExitFailed, ExitCode: &code,
		Stdout: tracking.HarnessOutput{Unavailable: true}, Stderr: tracking.HarnessOutput{Unavailable: true}}
}

func TestTask77RunLinksItsPRThenHandsTheCardToQA(t *testing.T) {
	eachLaunch(t, func(t *testing.T, l *liveRun) {
		l.lease(t, l.grant())
		linked, err := l.link(t, l.task, runPR)
		resourceOK(t, err)
		want := l.task
		want.PRURL, want.Revision = runPR, l.task.Revision+1
		got := linked
		got.RunContentEdits, got.UpdatedAt = want.RunContentEdits, want.UpdatedAt
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("linked card = %+v, want %+v", got, want)
		}
		audits := l.audits(t)
		event := audits[len(audits)-1]
		if event.Kind != "task.updated" || event.RunID != l.run.ID || event.Actor != "delegate" || event.PRURL != runPR ||
			event.PreviousPRURL != "" || event.Revision != linked.Revision {
			t.Fatalf("the audit does not say which run linked: %+v", event)
		}
		again, err := l.link(t, linked, runPR)
		resourceOK(t, err)
		if again.PRURL != runPR {
			t.Fatalf("repeated link: %+v", again)
		}
		report := tracking.CardUpdate{Status: tracking.StatusComplete, Phase: "qa", DestinationStatus: tracking.StatusQueued, Actor: "shipit-delegate", Summary: "Done"}
		_, err = l.client.ReportCard(t.Context(), l.owner, l.task.ID, l.task.Revision, report)
		resourceError(t, err, tracking.ErrConflict)
		fresh, err := l.client.GetTask(t.Context(), l.owner, l.task.ID)
		resourceOK(t, err)
		receipt, err := l.client.ReportCard(t.Context(), l.owner, l.task.ID, fresh.Revision, report)
		resourceOK(t, err)
		if receipt.Task.Phase != "qa" || receipt.Task.Status != tracking.StatusQueued || receipt.Task.PRURL != runPR || receipt.Audit.RunID != l.run.ID {
			t.Fatalf("hand-off: %+v", receipt)
		}
		_, err = l.local.FinishHarnessExecution(l.launch, crashed())
		resourceOK(t, err)
		entries, err := l.local.ListInboxEntries(l.owner, tracking.InboxFilter{}, tracking.PageRequest{})
		resourceOK(t, err)
		if done := l.current(t); !reflect.DeepEqual(done, receipt.Task) || len(entries.Items) != 0 {
			t.Fatalf("the exit changed the reported card: %+v %+v", done, entries.Items)
		}
	})
}

// A failure after the link still retries the card, and a daemon that finds
// the run after a restart still fails it.
func TestTask77LinkKeepsRetryAndRecovery(t *testing.T) {
	eachLaunch(t, func(t *testing.T, l *liveRun) {
		l.lease(t, l.grant())
		_, err := l.link(t, l.task, runPR)
		resourceOK(t, err)
		_, err = l.local.FinishHarnessExecution(l.launch, crashed())
		resourceOK(t, err)
		if task := l.current(t); task.Status != tracking.StatusQueued || task.Retry.Attempt != 1 || task.PRURL != runPR {
			t.Fatalf("a crash after the link: %+v", task)
		}
	})
	eachLaunch(t, func(t *testing.T, l *liveRun) {
		l.lease(t, l.grant())
		_, err := l.link(t, l.task, runPR)
		resourceOK(t, err)
		resourceOK(t, l.local.RecoverInterruptedExecutions(t.Context()))
		entries, err := l.local.ListInboxEntries(l.owner, tracking.InboxFilter{}, tracking.PageRequest{})
		resourceOK(t, err)
		if task := l.current(t); task.Status != tracking.StatusFailed || task.PRURL != runPR || len(entries.Items) != 1 {
			t.Fatalf("recovery after the link: %+v, %d inbox items", task, len(entries.Items))
		}
	})
}

// Recovery fails a card its run left running, edited or not. An edit made
// after the run's final report belongs to a card the run already handed over.
func TestTask77RecoveryOfAnEditedCard(t *testing.T) {
	edit := func(t *testing.T, l *liveRun) {
		task := l.current(t)
		_, err := l.local.UpdateTask(l.owner, task.ID, task.Revision, tracking.TaskDraft{Title: "Edited by the user", Priority: task.Priority})
		resourceOK(t, err)
	}
	report := func(input tracking.CardUpdate) func(*testing.T, *liveRun) {
		return func(t *testing.T, l *liveRun) {
			_, err := l.report(t, input)
			resourceOK(t, err)
		}
	}
	for name, c := range map[string]struct {
		acts   []func(*testing.T, *liveRun)
		phase  tracking.Phase
		status tracking.Status
	}{
		"never reported":        {[]func(*testing.T, *liveRun){edit}, "build", tracking.StatusFailed},
		"progress then edit":    {[]func(*testing.T, *liveRun){report(tracking.CardUpdate{Status: tracking.StatusRunning}), edit}, "build", tracking.StatusFailed},
		"handed over to run QA": {[]func(*testing.T, *liveRun){report(tracking.CardUpdate{Status: tracking.StatusComplete, Phase: "qa", DestinationStatus: tracking.StatusRunning}), edit}, "qa", tracking.StatusRunning},
		"finished in place":     {[]func(*testing.T, *liveRun){report(tracking.CardUpdate{Status: tracking.StatusComplete, Phase: "build", DestinationStatus: tracking.StatusRunning}), edit, edit}, "build", tracking.StatusRunning},
	} {
		t.Run(name, func(t *testing.T) {
			eachLaunch(t, func(t *testing.T, l *liveRun) {
				l.lease(t, l.grant())
				for _, act := range c.acts {
					act(t, l)
				}
				before := l.current(t)
				resourceOK(t, l.local.RecoverInterruptedExecutions(t.Context()))
				after := l.current(t)
				if after.Phase != c.phase || after.Status != c.status || after.Title != before.Title {
					t.Fatalf("recovery left %s/%s %q, want %s/%s", after.Phase, after.Status, after.Title, c.phase, c.status)
				}
				if c.status == tracking.StatusRunning && !reflect.DeepEqual(after, before) {
					t.Fatalf("recovery changed the card: %+v", after)
				}
				entries, err := l.local.ListInboxEntries(l.owner, tracking.InboxFilter{}, tracking.PageRequest{})
				resourceOK(t, err)
				if len(entries.Items) != 1 || entries.Items[0].Kind != tracking.InboxInterruptedRun {
					t.Fatalf("recovery notices: %+v", entries.Items)
				}
			})
		})
	}
}

// The user's own edits of a running card leave the run able to link.
func TestTask77RunLinksAfterContentEditsAndProgress(t *testing.T) {
	eachLaunch(t, func(t *testing.T, l *liveRun) {
		edited, err := l.local.UpdateTask(l.owner, l.task.ID, l.task.Revision, tracking.TaskDraft{Title: "Renamed by the user", Priority: tracking.P1})
		resourceOK(t, err)
		l.lease(t, l.grant())
		_, err = l.report(t, tracking.CardUpdate{Status: tracking.StatusRunning})
		resourceOK(t, err)
		linked, err := l.link(t, l.current(t), runPR)
		resourceOK(t, err)
		if linked.Title != edited.Title || linked.PRURL != runPR {
			t.Fatalf("link after an edit and a progress report: %+v", linked)
		}
	})
}

func TestTask77RunMayOnlyAddTheLink(t *testing.T) {
	l := newLiveRun(t, false).started(t)
	other, err := l.local.CreateFlowTask(l.view, tracking.NewTask{Title: "Another card"})
	resourceOK(t, err)
	key := l.lease(t, l.grant())
	change := func(edit func(*tracking.TaskDraft)) func(*testing.T, tracking.Task) error {
		return func(t *testing.T, task tracking.Task) error {
			draft := linkDraft(task, runPR)
			edit(&draft)
			_, err := l.client.UpdateTask(t.Context(), l.owner, task.ID, task.Revision, draft)
			return err
		}
	}
	to := func(url string) func(*testing.T, tracking.Task) error {
		return change(func(d *tracking.TaskDraft) { d.PRURL = &url })
	}
	as := func(grant flowGrant) func(*testing.T, tracking.Task) error {
		return func(t *testing.T, task tracking.Task) error {
			l.lease(t, grant)
			_, err := l.link(t, task, runPR)
			return err
		}
	}
	type refusal struct {
		name   string
		update func(*testing.T, tracking.Task) error
		want   error
	}
	refused := func(t *testing.T, cases []refusal) {
		t.Helper()
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				before, events := l.current(t), len(l.audits(t))
				if err := c.update(t, before); !errors.Is(err, c.want) {
					t.Fatalf("got %v, want %v", err, c.want)
				}
				if after := l.current(t); !reflect.DeepEqual(after, before) || len(l.audits(t)) != events {
					t.Fatalf("the refused update changed the card: %+v", after)
				}
			})
		}
	}
	edits := []refusal{
		{"title too", change(func(d *tracking.TaskDraft) { d.Title = "Mine" }), ErrFlowCredential},
		{"description too", change(func(d *tracking.TaskDraft) { d.Description += "!" }), ErrFlowCredential},
		{"priority too", change(func(d *tracking.TaskDraft) { d.Priority = tracking.P1 }), ErrFlowCredential},
		{"omitted priority", change(func(d *tracking.TaskDraft) { d.Priority = 0 }), ErrFlowCredential},
		{"label added", change(func(d *tracking.TaskDraft) { d.Labels = append(d.Labels, "extra") }), ErrFlowCredential},
		{"labels cleared", change(func(d *tracking.TaskDraft) { d.Labels = nil }), ErrFlowCredential},
		{"labels reordered", change(func(d *tracking.TaskDraft) { slices.Reverse(d.Labels) }), ErrFlowCredential},
		{"no link", change(func(d *tracking.TaskDraft) { d.PRURL = nil }), ErrFlowCredential},
		{"empty link", to(""), ErrFlowCredential},
	}
	t.Run("without a link", func(t *testing.T) {
		refused(t, slices.Concat(edits, []refusal{
			{"plain http", to("http://github.com/example/widgets/pull/42"), tracking.ErrInvalid},
			{"URL credential", to("https://token@github.com/example/widgets/pull/42"), tracking.ErrInvalid},
			{"URL query", to(runPR + "?token=fixture"), tracking.ErrInvalid},
			{"not a URL", to("pull 42"), tracking.ErrInvalid},
			{"stale revision", func(t *testing.T, task tracking.Task) error {
				task.Revision--
				_, err := l.link(t, task, runPR)
				return err
			}, tracking.ErrConflict},
			{"future revision", func(t *testing.T, task tracking.Task) error {
				task.Revision++
				_, err := l.link(t, task, runPR)
				return err
			}, tracking.ErrConflict},
			{"another card", func(t *testing.T, _ tracking.Task) error {
				_, err := l.link(t, other, runPR)
				return err
			}, ErrFlowCredential},
			{"another project", func(t *testing.T, task tracking.Task) error {
				_, err := l.client.UpdateTask(t.Context(), projectTwo, task.ID, task.Revision, linkDraft(task, runPR))
				return err
			}, ErrFlowCredential},
			{"watcher", as(flowGrant{role: flowWatcher, owner: l.owner, task: l.task.ID, phase: "build"}), ErrFlowCredential},
			{"watcher with a run", as(flowGrant{role: flowWatcher, owner: l.owner, task: l.task.ID, run: l.run.ID}), ErrFlowCredential},
			{"phase script", as(flowGrant{role: flowScript, owner: l.owner, phase: "build"}), ErrFlowCredential},
			{"cardless run", as(flowGrant{role: flowAgent, owner: l.owner, run: l.run.ID}), ErrFlowCredential},
			{"agent without a run", as(flowGrant{role: flowAgent, owner: l.owner, task: l.task.ID}), ErrFlowCredential},
			{"unknown run", as(flowGrant{role: flowAgent, owner: l.owner, task: l.task.ID, run: "run_" + tracking.RunID(strings.Repeat("d", 32))}), ErrFlowCredential},
			{"unknown credential", func(t *testing.T, task tracking.Task) error {
				t.Setenv(FlowLeaseEnv, strings.Repeat("0", 64))
				_, err := l.link(t, task, runPR)
				return err
			}, ErrFlowCredential},
		}))
		if got := l.current(t); got.PRURL != "" {
			t.Fatalf("a refusal linked %q", got.PRURL)
		}
	})
	raw := func(t *testing.T, members map[string]string) {
		t.Helper()
		before := l.current(t)
		for member, want := range members {
			params := fmt.Sprintf(`"project_id":%q,"task_id":%q,"revision":%d,"title":%q,"description":%q,"priority":2,"labels":["api","ui"],`,
				l.owner, before.ID, before.Revision, before.Title, before.Description)
			if !strings.HasPrefix(member, `"pr_url"`) {
				params += fmt.Sprintf(`"pr_url":%q,`, runPR)
			}
			request := `{"version":1,"method":"task.update","params":{` + params + member + `},"credential":"` + key + `"}` + "\n"
			if reply := string(rawTracking(t, Config{RuntimeDir: l.client.RuntimeDir}, request)); reply != `{"version":1,"error":"`+want+`"}`+"\n" {
				t.Errorf("%s: %s", member, reply)
			}
		}
		if after := l.current(t); !reflect.DeepEqual(after, before) {
			t.Fatalf("a refused request changed the card: %+v", after)
		}
	}
	t.Run("raw requests", func(t *testing.T) {
		raw(t, map[string]string{
			`"run_id":"run_` + strings.Repeat("d", 32) + `"`: "flow_credential_denied",
			`"run_id":"` + string(l.run.ID) + `"`:            "invalid_request",
			`"status":"complete"`:                            "invalid_request",
			`"pr_url":null`:                                  "invalid_request",
			`"pr_url":""`:                                    "flow_credential_denied",
		})
	})
	t.Run("with a link", func(t *testing.T) {
		_, err := l.link(t, l.current(t), runPR)
		resourceOK(t, err)
		// "empty link" now asks to clear the card's link.
		refused(t, append(edits, refusal{"replaced link", to("https://github.com/example/widgets/pull/43"), ErrFlowCredential}))
	})
	t.Run("the user is not limited", func(t *testing.T) {
		t.Setenv(FlowLeaseEnv, "")
		draft := linkDraft(l.current(t), "https://github.com/example/widgets/pull/43")
		draft.Title = "Edited by the user"
		got, err := l.client.UpdateTask(t.Context(), l.owner, l.task.ID, l.current(t).Revision, draft)
		resourceOK(t, err)
		if got.PRURL != *draft.PRURL || got.Title != draft.Title {
			t.Fatalf("user edit: %+v", got)
		}
	})
}

// A draft without a link keeps the card's link; an empty link clears it.
func TestTask77UserClearsTheLink(t *testing.T) {
	l := newLiveRun(t, false).started(t)
	linked, err := l.link(t, l.task, runPR)
	resourceOK(t, err)
	draft := linkDraft(linked, "")
	draft.PRURL = nil
	kept, err := l.client.UpdateTask(t.Context(), l.owner, linked.ID, linked.Revision, draft)
	resourceOK(t, err)
	if kept.PRURL != runPR {
		t.Fatalf("an edit without a link changed it: %+v", kept)
	}
	cleared, err := l.link(t, kept, "")
	resourceOK(t, err)
	if cleared.PRURL != "" || cleared.Revision != kept.Revision+1 || !reflect.DeepEqual(l.current(t), cleared) {
		t.Fatalf("cleared card: %+v", cleared)
	}
	audits := l.audits(t)
	if event := audits[len(audits)-1]; event.Kind != "task.updated" || event.PreviousPRURL != runPR || event.PRURL != "" || event.Revision != cleared.Revision {
		t.Fatalf("audit of the cleared link: %+v", event)
	}
}

// Only the empty link changes on the wire: a nil link stays out of the request.
func TestTask77UpdateRequestLink(t *testing.T) {
	t.Setenv(FlowLeaseEnv, "")
	task := tracking.TaskID(strings.Repeat("a", 32))
	link, empty := runPR, ""
	for _, c := range []struct {
		url  *string
		wire string
	}{{nil, ""}, {&link, `"pr_url":"` + runPR + `",`}, {&empty, `"pr_url":"",`}} {
		frame, err := trackingRequest(taskUpdate, taskDraft{taskScope{projectScope{projectTwo}, task}, 3, tracking.TaskDraft{PRURL: c.url, Title: "Title", Priority: tracking.P2, Labels: []string{}}})
		resourceOK(t, err)
		want := fmt.Sprintf(`{"version":1,"method":"task.update","params":{"project_id":%q,"task_id":%q,"revision":3,%s"title":"Title","description":"","priority":2,"labels":[]}}`+"\n", projectTwo, task, c.wire)
		if string(frame) != want {
			t.Errorf("request = %s, want %s", frame, want)
		}
	}
}

// The run is held to the card while it runs it: once the card left it, by a
// person or by the run's own report, the credential links nothing.
func TestTask77RunCannotLinkACardThatLeftIt(t *testing.T) {
	report := func(input tracking.CardUpdate) func(*testing.T, *liveRun) {
		return func(t *testing.T, l *liveRun) {
			_, err := l.report(t, input)
			resourceOK(t, err)
		}
	}
	for name, leave := range map[string]func(*testing.T, *liveRun){
		"moved to another phase": func(t *testing.T, l *liveRun) { l.move(t, "qa", tracking.StatusQueued) },
		"moved while running":    func(t *testing.T, l *liveRun) { l.move(t, "qa", tracking.StatusRunning) },
		"requeued in place":      func(t *testing.T, l *liveRun) { l.move(t, "build", tracking.StatusQueued) },
		"moved away and back": func(t *testing.T, l *liveRun) {
			l.move(t, "qa", tracking.StatusQueued)
			l.move(t, "build", tracking.StatusRunning)
		},
		"reported":                    report(tracking.CardUpdate{Status: tracking.StatusComplete}),
		"reported and left running":   report(tracking.CardUpdate{Status: tracking.StatusComplete, Phase: "build", DestinationStatus: tracking.StatusRunning}),
		"progressed to another phase": report(tracking.CardUpdate{Status: tracking.StatusRunning, Phase: "qa"}),
		"crashed": func(t *testing.T, l *liveRun) {
			_, err := l.local.FinishHarnessExecution(l.launch, crashed())
			resourceOK(t, err)
		},
		"crashed after it was moved back": func(t *testing.T, l *liveRun) {
			l.move(t, "build", tracking.StatusRunning)
			_, err := l.local.FinishHarnessExecution(l.launch, crashed())
			resourceOK(t, err)
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachLaunch(t, func(t *testing.T, l *liveRun) {
				l.lease(t, l.grant())
				leave(t, l)
				before := l.current(t)
				_, err := l.link(t, before, runPR)
				resourceError(t, err, ErrFlowCredential)
				if after := l.current(t); !reflect.DeepEqual(after, before) {
					t.Fatalf("the refused link changed the card: %+v", after)
				}
			})
		})
	}
	t.Run("not started yet", func(t *testing.T) {
		l := newLiveRun(t, true)
		l.lease(t, l.grant())
		_, err := l.link(t, l.current(t), runPR)
		resourceError(t, err, ErrFlowCredential)
		_, err = l.link(t, l.move(t, "build", tracking.StatusRunning), runPR)
		resourceError(t, err, ErrFlowCredential)
	})
	t.Run("an earlier run", func(t *testing.T) {
		l := newLiveRun(t, false).started(t)
		earlier := l.grant()
		_, err := l.local.FinishHarnessExecution(l.launch, crashed())
		resourceOK(t, err)
		queued := l.current(t)
		claim, _, err := l.local.TriggerAutopilot(l.view, "build", queued.ID, queued.Revision, "fixture")
		resourceOK(t, err)
		l.run, err = l.local.BindRun(l.owner, claim.ID, claim.Revision)
		resourceOK(t, err)
		_, err = l.resources.Acquire(t.Context(), l.owner, l.run.ID, l.repo, l.commit, nil)
		resourceOK(t, err)
		bundle, err := l.local.GetRunResources(l.owner, l.run.ID)
		resourceOK(t, err)
		_, l.launch, err = l.local.RecordHarnessLaunch(l.owner, l.run.ID, l.run.Revision, bundle.Revision, "codex", nil)
		resourceOK(t, err)
		l.started(t)
		l.lease(t, earlier)
		_, err = l.link(t, l.task, runPR)
		resourceError(t, err, ErrFlowCredential)
		l.lease(t, l.grant())
		_, err = l.link(t, l.task, runPR)
		resourceOK(t, err)
	})
}

// Unreadable run evidence is the store's fault, not a refusal the run can read as final.
func TestTask77CorruptRunEvidence(t *testing.T) {
	for name, c := range map[string]struct {
		interactive bool
		change      func(*liveRun) store.Change
	}{
		"card run": {false, func(l *liveRun) store.Change {
			return store.Change{Namespace: "execution.card_runs." + string(l.owner) + "." + string(l.task.ID), Key: string(l.run.ID), Value: []byte("{}")}
		}},
		"managed launch": {true, func(l *liveRun) store.Change {
			return store.Change{Namespace: "execution.harness." + string(l.owner), Key: string(l.run.ID), Value: []byte("{}")}
		}},
		"missing managed launch": {true, func(l *liveRun) store.Change {
			return store.Change{Namespace: "execution.harness." + string(l.owner), Key: string(l.run.ID), Delete: true}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLiveRun(t, c.interactive).started(t)
			l.lease(t, l.grant())
			resourceOK(t, l.db.Write([]store.Change{c.change(l)}, []store.NewEvent{{Namespace: "fixture"}}))
			_, err := l.link(t, l.task, runPR)
			resourceError(t, err, store.ErrCorrupt)
			if after := l.current(t); after.PRURL != "" {
				t.Fatalf("linked on corrupt evidence: %+v", after)
			}
		})
	}
	t.Run("a report still conflicts", func(t *testing.T) {
		l := newLiveRun(t, true).started(t)
		l.lease(t, l.grant())
		resourceOK(t, l.db.Write([]store.Change{{Namespace: "execution.harness." + string(l.owner), Key: string(l.run.ID), Value: []byte("{}")}},
			[]store.NewEvent{{Namespace: "fixture"}}))
		_, err := l.report(t, tracking.CardUpdate{Status: tracking.StatusComplete})
		resourceError(t, err, tracking.ErrConflict)
		_, err = l.local.UpdateCard(l.view, l.task.ID, l.task.Revision, tracking.CardUpdate{Status: tracking.StatusComplete, Actor: "shipit-delegate", Summary: "Done", RunID: l.run.ID}, true)
		resourceError(t, err, tracking.ErrConflict)
		resourceError(t, err, store.ErrCorrupt)
	})
}
