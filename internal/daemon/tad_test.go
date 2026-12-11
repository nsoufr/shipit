package daemon

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/tracking"
)

func TestTADWireRejectsMalformedRequests(t *testing.T) {
	cfg := layout(t)
	cancel, done := start(t, cfg)
	defer func() { cancel(); stopped(t, done) }()
	client := Client{RuntimeDir: cfg.RuntimeDir}
	_, err := client.CreateProject(t.Context(), projectOne, tracking.ProjectDraft{Name: "Monitoring"})
	check(t, err)
	task, err := client.CreateTask(t.Context(), projectOne, tracking.NewTask{Title: "Pending delivery"})
	check(t, err)
	before, err := client.InspectTAD(t.Context(), projectOne, task.ID, "")
	check(t, err)
	scope := fmt.Sprintf(`"project_id":%q,"task_id":%q`, projectOne, task.ID)
	for _, tc := range []struct{ name, method, params, code string }{
		{"null optional ID", tadInspect, scope + `,"schedule_id":null`, "invalid_request"},
		{"unknown action member", tadInspect, scope + `,"run":true`, "invalid_request"},
		{"duplicate task", tadInspect, scope + fmt.Sprintf(`,"task_id":%q`, task.ID), "invalid_request"},
		{"invalid history window", tadHistory, scope + `,"window":0`, "invalid_input"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := fmt.Sprintf("{\"version\":1,\"method\":%q,\"params\":{%s}}\n", tc.method, tc.params)
			want := fmt.Sprintf("{\"version\":1,\"error\":%q}\n", tc.code)
			if got := rawTracking(t, cfg, req); string(got) != want {
				t.Fatalf("response %.256s, want %s", got, want)
			}
		})
	}
	withoutObject := rawTracking(t, cfg, "{\"version\":1,\"method\":\"tad.inspect\",\"params\":[]}\n")
	if string(withoutObject) != "{\"version\":1,\"error\":\"invalid_request\"}\n" {
		t.Fatalf("unexpected response for missing parameter object: %s", withoutObject)
	}
	view, err := client.InspectTAD(t.Context(), projectOne, task.ID, "")
	check(t, err)
	if view.Plan != nil || view.Schedule != nil || !reflect.DeepEqual(view, before) {
		t.Fatalf("malformed requests mutated monitoring: %+v", view)
	}
}

func TestTADClientVerifiesDecisionScopeAndHistory(t *testing.T) {
	task := tracking.TaskID(strings.Repeat("3", 32))
	schedule := strings.Repeat("4", 32)
	at := time.Date(2026, 2, 3, 0, 0, 0, 123, time.UTC)
	input := tracking.TADDecisionInput{Action: tracking.TADRun, Actor: "Fixture", Revision: 2}
	decision := tracking.TADDecision{TADDecisionInput: input, ProjectID: projectOne, TaskID: task, ScheduleID: schedule, Window: 1,
		Version: 1, DecidedAt: at, IntentAt: at, DueAt: at.Add(-time.Hour), InboxID: tracking.InboxID(strings.Repeat("5", 32))}
	other := decision
	other.TaskID = tracking.TaskID(strings.Repeat("6", 32))
	scope := "tracking.tad_decisions." + string(projectOne) + "." + string(task) + "." + schedule + ".1"
	cursor := scope + ":0000000000000001"
	for _, tc := range []struct {
		name   string
		page   tracking.PageRequest
		result tracking.Page[tracking.TADDecision]
		valid  bool
	}{
		{"terminal page", tracking.PageRequest{}, tracking.Page[tracking.TADDecision]{Items: []tracking.TADDecision{decision}}, true},
		{"continuous page", tracking.PageRequest{Limit: 1}, tracking.Page[tracking.TADDecision]{Items: []tracking.TADDecision{decision}, NextCursor: cursor}, true},
		{"foreign version", tracking.PageRequest{}, tracking.Page[tracking.TADDecision]{Items: []tracking.TADDecision{other}}, false},
		{"over limit", tracking.PageRequest{Limit: 1}, tracking.Page[tracking.TADDecision]{Items: []tracking.TADDecision{decision, decision}}, false},
		{"malformed page request cursor", tracking.PageRequest{Cursor: "bogus"}, tracking.Page[tracking.TADDecision]{Items: []tracking.TADDecision{}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			peer, closePeer := evidenceResultPeer(t, tadHistory, tc.result)
			_, err := peer.ListTADDecisions(t.Context(), projectOne, task, schedule, 1, tc.page)
			closePeer()
			if (err == nil) != tc.valid {
				t.Fatalf("history validity %v, want %v", err, tc.valid)
			}
		})
	}
	peer, closePeer := trackingReplyPeer(t, tadInspect, []byte(fmt.Sprintf(`{"version":1,"result":{"project_id":%q,"task_id":%q,"task_revision":1,"plan_version":0,"available_source":{},"plan":null}}`+"\n", projectOne, task)))
	_, err := peer.InspectTAD(t.Context(), projectOne, task, "")
	closePeer()
	if !errors.Is(err, ErrProtocol) {
		t.Fatalf("null plan was accepted: %v", err)
	}
}
