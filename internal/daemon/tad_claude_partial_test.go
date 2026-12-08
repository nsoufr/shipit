package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTADClaudeMixedDenialRetainsIndependentDefect(t *testing.T) {
	f, task, deployed := setupTADDaemon(t, `{"harness":"claude-code","model":"`+claudeFixtureModel+`"}`)
	db, err := store.Open(filepath.Join(f.cfg.DataDir, dbName))
	check(t, err)
	local := tracking.NewLocal(db, nil)
	for _, step := range []tracking.WorkflowStep{tracking.StartQA, tracking.ReportQAPass} {
		task, err = local.TransitionTask(f.owner, task.ID, task.Revision, step, task.PR)
		check(t, err)
	}
	check(t, db.Close())
	output := filepath.Join(t.TempDir(), "actual-production-response")
	payload := qaJSON(t, tracking.TADReading{Deployment: "verified-fixture", Revision: deployed,
		Environment: "production", Service: "fixture", Value: "regressed"})
	check(t, os.WriteFile(output, []byte(payload), 0600))
	checks := []tracking.TADCheck{
		{ID: "api", Service: "fixture", Command: "/bin/cat " + qaShellQuote(output), Expected: "healthy", Defect: "regressed"},
		{ID: "edge", Service: "fixture", Command: "/bin/cat /unavailable-approved-fixture", Expected: "healthy", Defect: "regressed"},
	}
	const cwd = "SHIPIT_FIXTURE_WORKSPACE"
	apiCommand := tadWrappedCommand(checks[0].Command, cwd, deployed)
	edgeCommand := tadWrappedCommand(checks[1].Command, cwd, deployed)
	receipt := tadFixtureReceipt(0, payload, "")
	report := qaJSON(t, map[string]any{"checks": []tadToolIndex{{ID: "api", ToolID: "toolu_api"}, {ID: "edge", ToolID: "toolu_edge"}}})
	stream := claudeInit(t, 1, cwd, claudeFixtureModel, "acceptEdits") +
		claudeFrame(t, 2, "assistant", map[string]any{"parent_tool_use_id": nil, "message": map[string]any{
			"id": "msg_tad", "type": "message", "role": "assistant", "model": claudeFixtureModel,
			"content": []any{
				map[string]any{"type": "tool_use", "id": "toolu_api", "name": "Bash", "input": map[string]any{"command": apiCommand}},
				map[string]any{"type": "tool_use", "id": "toolu_edge", "name": "Bash", "input": map[string]any{"command": edgeCommand}},
			}}}) +
		claudeFrame(t, 3, "user", map[string]any{"parent_tool_use_id": nil,
			"message": map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "toolu_api", "is_error": false, "content": receipt},
				map[string]any{"type": "tool_result", "tool_use_id": "toolu_edge", "is_error": true, "content": "fixture denied"},
			}}}) +
		claudeFrame(t, 4, "system", map[string]any{"subtype": "permission_denied", "tool_name": "Bash", "tool_use_id": "toolu_edge"}) +
		claudeResult(t, 5, 0, "success", map[string]any{"result": report, "permission_denials": []any{
			map[string]any{"tool_name": "Bash", "tool_use_id": "toolu_edge", "tool_input": map[string]any{"command": edgeCommand}},
		}})
	script := "test \"$5\" = --permission-mode=acceptEdits\n" +
		"test \"$7\" = --model=" + claudeFixtureModel + "\ninput=$(/bin/cat)\n" +
		"command=$(printf '%s' " + codexShellLiteral(apiCommand) + " | sed \"s|" + cwd + "|$PWD|g\")\n" +
		"printf '%s\\n' \"$input\" | grep -Fx -- \"$command\" >/dev/null\n" +
		"actual=$(sh -c \"$command\"; printf x)\n" +
		"test \"$actual\" = " + codexShellLiteral(receipt+"x") + "\n" +
		"printf '%s' " + codexShellLiteral(stream) + " | sed \"s|" + cwd + "|$PWD|g\"\n"
	adapter := claudeFixture(t, script)
	inv, err := adapter.Invocation(harness.ClaudeRequest{Prompt: "fixture", Timeout: time.Second})
	check(t, err)
	f.cfg.nativeClaudePath = inv.Executable
	cancel, done := start(t, f.cfg)
	defer func() { cancel(); stopped(t, done) }()
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	view := waitTADView(t, client, f, task.ID, func(v tracking.TADView) bool { return v.Schedule != nil })
	_, err = client.PublishTADPlan(t.Context(), f.owner, task.ID, view.TaskRevision, 0, tracking.TADPlanInput{
		Actor: "Fixture", Source: view.Source, Instructions: "Read both approved service queries.", Environment: "production",
		Capability: tracking.TADShellCapability, Checks: checks,
	})
	check(t, err)
	view, err = client.InspectTAD(t.Context(), f.owner, task.ID, "")
	check(t, err)
	_, err = client.DecideTAD(t.Context(), f.owner, task.ID, view.Schedule.ID, 1,
		tracking.TADDecisionInput{Action: tracking.TADRun, Actor: "Fixture", Revision: view.Schedule.Jobs[0].Revision})
	check(t, err)
	view = waitTADView(t, client, f, task.ID, func(v tracking.TADView) bool { return len(v.Attempts) == 1 && v.Attempts[0].Outcome != "" })
	a := view.Attempts[0]
	if a.Outcome != tracking.TADPartial || len(a.Readings) != 2 || a.Evidence == nil ||
		a.Readings[0].Outcome != tracking.TADDefect || !a.Readings[0].DefectTask.Valid() ||
		a.Readings[1].Outcome != tracking.TADInconclusive || a.Readings[1].Reading != nil {
		t.Fatalf("the denied check hid the separately executed defect or acquired false evidence: %+v", a)
	}
	delivered, err := client.GetTask(t.Context(), f.owner, task.ID)
	check(t, err)
	if delivered.Delivery.State != tracking.DeliveryDeployed || delivered.Phase != tracking.PhaseShip ||
		delivered.Status != tracking.StatusWaitingForUser || delivered.Revision != task.Revision {
		t.Fatalf("actual TAD execution rewrote the delivered Ship workflow: %+v", delivered)
	}
}

func TestTADClaudeDoesNotCertifyAmbiguousDeniedToolIDs(t *testing.T) {
	revision := strings.Repeat("a", 40)
	const cwd = "/owned"
	check := tracking.TADCheck{ID: "api", Command: "approved command"}
	wrapped := tadWrappedCommand(check.Command, cwd, revision)
	assistant := func(command, tool string, frame int) string {
		return claudeFrame(t, frame, "assistant", map[string]any{"parent_tool_use_id": nil, "message": map[string]any{
			"id": "msg_tad", "type": "message", "role": "assistant", "model": claudeFixtureModel,
			"content": []any{map[string]any{"type": "tool_use", "id": "toolu_fixture", "name": tool,
				"input": map[string]any{"command": command}}}}})
	}
	denial := func(id, tool, command string) map[string]any {
		return map[string]any{"tool_name": tool, "tool_use_id": id, "tool_input": map[string]any{"command": command}}
	}
	terminal := func(denials ...map[string]any) string {
		return claudeResult(t, 3, 0, "success", map[string]any{"permission_denials": denials})
	}
	okDenial := denial("toolu_fixture", "Bash", wrapped)
	good := assistant(wrapped, "Bash", 1)
	fakeReceipt := claudeFrame(t, 2, "user", map[string]any{"parent_tool_use_id": nil, "message": map[string]any{
		"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_fixture",
			"is_error": false, "content": qaReceiptStart + "0 2\n{}" + qaReceiptEnd}}}})
	for _, scenario := range []string{
		"bad json", "missing ID", "unsupported tool", "duplicate ID list", "reused use ID",
		"different command", "denial without actual use", "contradictory receipt", "ambiguous notice", "reused notice",
	} {
		var stream string
		switch scenario {
		case "bad json":
			stream = "{"
		case "missing ID":
			stream = good + terminal(denial("", "Bash", wrapped))
		case "unsupported tool":
			stream = good + terminal(denial("toolu_fixture", "Write", wrapped))
		case "duplicate ID list":
			stream = good + terminal(okDenial, okDenial)
		case "reused use ID":
			stream = good + assistant(wrapped, "Bash", 2) + terminal(okDenial)
		case "different command":
			stream = good + terminal(denial("toolu_fixture", "Bash", "unapproved command"))
		case "denial without actual use":
			stream = terminal(okDenial)
		case "contradictory receipt":
			stream = good + fakeReceipt + terminal(okDenial)
		case "reused notice":
			notice := claudeFrame(t, 2, "system", map[string]any{"subtype": "permission_denied", "tool_name": "Bash", "tool_use_id": "toolu_fixture"})
			stream = good + notice + notice
		case "ambiguous notice":
			stream = good + claudeFrame(t, 2, "system", map[string]any{"subtype": "permission_denied", "tool_name": "Bash"})
		}
		_, valid := parseTADReadings(`{"checks":[{"id":"api","tool_id":"toolu_fixture"}]}`,
			stream, "claude", cwd, revision, []tracking.TADCheck{check})
		if valid {
			t.Fatalf("ambiguous permission metadata established authority: %s", scenario)
		}
	}
}
