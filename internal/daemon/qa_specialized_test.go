package daemon

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestQASpecializedApplicabilityAfterIndependentPass(t *testing.T) {
	f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
	local := w.runner.resources.local
	w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"/bin/cat >/dev/null\n"+
		"printf '%s' "+codexShellLiteral(correctnessFixtureAnswer(t, fixtureCorrectnessReport(f.head, f.commit, baseline.RunID), correctnessFixtureThread))+"\n")
	var group sync.WaitGroup
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	reviews, err := local.ListQACorrectness(tracking.PageRequest{})
	check(t, err)
	if len(reviews.Items) != 1 || reviews.Items[0].Outcome != tracking.QACorrectnessPass {
		t.Fatalf("independent correctness fixture did not pass: %+v", reviews)
	}
	review := reviews.Items[0]
	data, err := os.ReadFile(f.cfg.ConfigFile)
	check(t, err)
	settings := strings.Replace(string(data), `"roles":{`, `"roles":{"qa_applicability":{"harness":"codex","model":"applicability-model"},`, 1)
	check(t, os.WriteFile(f.cfg.ConfigFile, []byte(settings), 0600))
	source := map[string]any{"path": "payload", "line": 1, "revision": "head"}
	facets := make(map[string]any)
	for _, name := range []string{"ui", "api", "background"} {
		facets[name] = map[string]any{
			"disposition": "not_applicable", "behavior": "A local payload prints a fixed line",
			"rationale": "The changed executable only emits a local payload", "uncertainty": "",
			"sources": []any{source}, "changed_paths": []string{"payload"},
		}
	}
	answer := qaJSON(t, map[string]any{
		"head": f.head, "base": f.commit, "baseline_run": baseline.RunID, "correctness_run": review.RunID,
		"facets": facets,
	})
	const thread = "7d640589-9b5e-4278-a39b-506787297c9e"
	event := qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
		"type": "agent_message", "id": "applicability", "text": answer,
	}})
	stream := strings.Replace(codexFixtureStart, codexFixtureThread, thread, 1) + event + "\n" + codexFixtureComplete
	w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+
		"test \"$5\" = --model=applicability-model\n/bin/cat >/dev/null\nprintf '%s' "+codexShellLiteral(stream)+"\n")
	for range 2 {
		check(t, w.schedule(t.Context(), &group))
		group.Wait()
	}
	status, err := local.GetNativeStatus(f.owner, f.task.ID)
	check(t, err)
	if len(status.Candidates) != 3 {
		t.Fatalf("expected baseline, correctness and one applicability native run, got %+v", status.Candidates)
	}
	task, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	if task.Phase != tracking.PhaseQA || task.Status != tracking.StatusRunning || task.DecisionVersion != 0 {
		t.Fatalf("applicability changed workflow or decided QA: %+v", task)
	}
}

const (
	specializedBaselinePin = "FIXTURE_BASELINE_RUN"
	specializedReviewPin   = "FIXTURE_CORRECTNESS_RUN"
	specializedScopePin    = "FIXTURE_APPLICABILITY_RUN"
	specializedPlanPin     = "FIXTURE_UI_PLAN_RUN"
	specializedThread      = "7d640589-9b5e-4278-a39b-506787297c9e"
)

func fixtureSpecializedSource() correctnessSource {
	return correctnessSource{qaSource: qaSource{Path: "payload", Line: 1}, Revision: "head"}
}

func fixtureSpecializedFacets(dispositions ...string) *qaFacetDecisions {
	var sources [3]qaFacetDecision
	for index, disposition := range dispositions {
		uncertainty := ""
		if disposition == "unknown" {
			uncertainty = "A disabled entrypoint could affect this behavior"
		}
		sources[index] = qaFacetDecision{Disposition: disposition, Behavior: "Changed contributor fixture behavior",
			Rationale: "The pinned fixture defines the exercised behavior", Uncertainty: &uncertainty,
			Sources: []correctnessSource{fixtureSpecializedSource()}, ChangedPaths: []string{"payload"}}
	}
	return &qaFacetDecisions{UI: sources[0], API: sources[1], Background: sources[2]}
}

func fixtureSpecializedReport(f qaDaemonFixture, kind tracking.QASpecializedKind, baseline, correctness tracking.RunID) qaSpecializedReport {
	report := qaSpecializedReport{Head: f.head, Base: f.commit, BaselineRun: baseline, CorrectnessRun: correctness}
	if kind == tracking.QAApplicability {
		report.Facets = fixtureSpecializedFacets("required", "required", "required")
		return report
	}
	report.ApplicabilityRun = specializedScopePin
	scenario := qaUIScenario{ID: "render-payload", Source: fixtureSpecializedSource(), Action: "Run the synthetic repository browser-test entrypoint",
		Expected: "The synthetic test reports contributor payload", Environment: "Foreground synthetic local fixture with no server",
		Method: qaFixtureMethod, Command: "make check"}
	if kind == tracking.QAUIPlan {
		report.Scenarios = []qaUIScenario{scenario}
		return report
	}
	review := fixtureCorrectnessReport(f.head, f.commit, baseline)
	report.Review = &review
	switch kind {
	case tracking.QAUIExecute:
		report.UIPlanRun = specializedPlanPin
		exit := 0
		review.Checks = []correctnessCheck{{Command: scenario.Command, ToolID: "ui-case", ExpectedExit: &exit,
			OutputExcerpt: "contributor payload", Observation: "Synthetic test printed contributor payload"}}
		report.Observations = []qaSpecializedObservation{{ID: scenario.ID, Basis: "dynamic", Source: scenario.Source,
			Expected: scenario.Expected, Observed: "The synthetic test printed contributor payload", ToolID: "ui-case"}}
		report.Runtime = &qaFixtureScope{Method: qaFixtureMethod, Fixtures: "Only the owned checkout's synthetic payload",
			Ports: "none", Artifacts: "native_output", Cleanup: "The test exits in the foreground without a server"}
	case tracking.QAAPI, tracking.QABackground:
		dimensions := []string{"request_response", "authorization_isolation", "errors"}
		if kind == tracking.QABackground {
			dimensions = []string{"job_event", "retry_idempotency", "scheduling", "failures"}
		}
		for _, id := range dimensions {
			report.Observations = append(report.Observations, qaSpecializedObservation{ID: id, Basis: "source",
				Source: fixtureSpecializedSource(), Expected: "The synthetic fixture defines the behavior", Observed: "The pinned synthetic payload is constant"})
		}
	}
	return report
}

func enableSpecializedFixture(t *testing.T, f qaDaemonFixture, kinds ...tracking.QASpecializedKind) {
	t.Helper()
	data, err := os.ReadFile(f.cfg.ConfigFile)
	check(t, err)
	var roles strings.Builder
	for _, kind := range kinds {
		roles.WriteString(`"qa_` + string(kind) + `":{"harness":"codex","model":"fixture-` + string(kind) + `"},`)
	}
	settings := strings.Replace(string(data), `"roles":{`, `"roles":{`+roles.String(), 1)
	check(t, os.WriteFile(f.cfg.ConfigFile, []byte(settings), 0600))
}

func specializedFixtureEvent(t *testing.T, report qaSpecializedReport) string {
	t.Helper()
	return qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
		"type": "agent_message", "id": "specialized", "text": qaJSON(t, report),
	}}) + "\n"
}

func specializedFixtureScript(t *testing.T, report qaSpecializedReport, thread string, commandOutput string, commandExit int, mode string) string {
	t.Helper()
	const workspace = "SHIPIT_FIXTURE_WORKSPACE"
	prefix := strings.Replace(codexFixtureStart, codexFixtureThread, thread, 1)
	var prelude, item string
	if report.Review != nil && len(report.Review.Checks) != 0 {
		check := report.Review.Checks[0]
		wrapper := qaWrappedCommand(check.Command, workspace, report.Head)
		receipt := fmt.Sprintf("%s%d %d\n%s%s", qaReceiptStart, commandExit, len(commandOutput), commandOutput, qaReceiptEnd)
		published := receipt
		if mode == "truncated" {
			published = strings.TrimSuffix(receipt, qaReceiptEnd)
		}
		item = qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
			"type": "command_execution", "id": check.ToolID, "command": wrapper, "aggregated_output": published,
			"exit_code": 0, "status": "completed",
		}}) + "\n"
		prelude = "fixture_command=$(printf '%s' " + codexShellLiteral(wrapper) + " | sed \"s|" + workspace + "|$PWD|g\")\n" +
			"actual=$(sh -c \"$fixture_command\"; printf x)\n" +
			"test \"$actual\" = " + codexShellLiteral(receipt+"x") + " || exit 12\n"
	}
	return prelude + "printf '%s' " + codexShellLiteral(prefix+item+specializedFixtureEvent(t, report)+codexFixtureComplete) +
		" | sed \"s|" + workspace + "|$PWD|g; s/" + specializedBaselinePin + "/$baseline_pin/g; s/" + specializedReviewPin + "/$correctness_pin/g; s/" +
		specializedScopePin + "/$applicability_pin/g; s/" + specializedPlanPin + "/$plan_pin/g\"\n"
}

const specializedFixtureExtractPins = `baseline_pin=$(printf '%s\n' "$input" | sed -n 's/.*"Baseline":{"Run":"\([^"]*\)".*/\1/p')
correctness_pin=$(printf '%s\n' "$input" | sed -n 's/.*"Correctness":{"Run":"\([^"]*\)".*/\1/p')
applicability_pin=$(printf '%s\n' "$input" | sed -n 's/.*"Applicability":{"Run":"\([^"]*\)".*/\1/p')
plan_pin=$(printf '%s\n' "$input" | sed -n 's/.*"UIPlan":{"Run":"\([^"]*\)".*/\1/p')
`

// This foreground synthetic check owns an ephemeral loopback service and
// closes it before exit. It does not exercise a real application's API.
const specializedFixtureAPIServer = `cat > shipit_api_fixture.go <<'SHIPIT_FIXTURE'
package main
import ("fmt"; "net/http"; "net/http/httptest")
func main() {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()
	response, err := server.Client().Get(server.URL)
	if err != nil { panic(err) }
	defer response.Body.Close()
	if response.StatusCode != http.StatusAccepted { panic(response.Status) }
	fmt.Println("isolated fixture accepted")
}
SHIPIT_FIXTURE
trap 'rm -f -- shipit_api_fixture.go' EXIT
`

func TestQASpecializedSmoke(t *testing.T) {
	f := newQADaemonFixtureWithReport(t, correctnessFixtureReport)
	f.publication.mu.Lock()
	f.publication.enabled, f.publication.lost = true, true
	f.publication.mu.Unlock()
	enableCorrectnessFixture(t, f)
	kinds := []tracking.QASpecializedKind{tracking.QAApplicability, tracking.QAUIPlan, tracking.QAUIExecute, tracking.QAAPI, tracking.QABackground}
	enableSpecializedFixture(t, f, kinds...)
	marker := filepath.Join(t.TempDir(), "specialized-launches")
	var commands strings.Builder
	commands.WriteString(investigationCodexProbe + "case \"$5\" in\n--model=qa-model) (# fallback baseline\n" +
		qaCodexCheck(t, f.head, "make check", "", "", "") + ") ;;\n")
	correctness := fixtureCorrectnessReport(f.head, f.commit, specializedBaselinePin)
	commands.WriteString("--model=review-model)\ninput=$(/bin/cat)\n" +
		"pin=$(printf '%s\\n' \"$input\" | sed -n 's/^{\"BaselineRun\":\"\\([^\"]*\\)\".*/\\1/p')\ntest -n \"$pin\"\n" +
		"printf '%s' " + codexShellLiteral(correctnessFixtureAnswer(t, correctness, correctnessFixtureThread)) +
		" | sed \"s/" + specializedBaselinePin + "/$pin/g\" ;;\n")
	for i, kind := range kinds {
		report := fixtureSpecializedReport(f, kind, specializedBaselinePin, specializedReviewPin)
		thread := fmt.Sprintf("7d640589-9b5e-4278-a39b-506787297c%02d", i+10)
		commands.WriteString("--model=fixture-" + string(kind) + ")\ninput=$(/bin/cat)\n" + specializedFixtureExtractPins +
			"test -n \"$baseline_pin\" && test -n \"$correctness_pin\"\n" +
			"test \"$(git rev-parse HEAD)\" = " + codexShellLiteral(f.head) + "\n" +
			"printf '%s\\n' \"$input\" | grep -F " + codexShellLiteral(correctnessFixtureReport) + " >/dev/null\n" +
			"printf '%s %s\\n' " + codexShellLiteral(string(kind)) + " \"$PWD\" >> " + codexShellLiteral(marker) + "\n")
		output := "contributor payload\n"
		if kind == tracking.QAAPI {
			commands.WriteString(specializedFixtureAPIServer)
			exit := 0
			report.Review.Checks = []correctnessCheck{{Command: "go run shipit_api_fixture.go", ToolID: "api-check", ExpectedExit: &exit,
				OutputExcerpt: "isolated fixture accepted", Observation: "The synthetic loopback server returned 202"}}
			report.Runtime = &qaFixtureScope{Method: qaFixtureMethod, Fixtures: "Owned generated program with an in-process synthetic HTTP fixture",
				Ports: "fixture_ephemeral", Artifacts: "native_output", Cleanup: "The foreground program closes the ephemeral loopback listener and removes its fixture source"}
			report.Observations[0].Basis, report.Observations[0].ToolID = "dynamic", "api-check"
			report.Observations[0].Observed = "The synthetic loopback server returned 202"
			output = "isolated fixture accepted\n"
		}
		if kind == tracking.QAUIExecute {
			commands.WriteString("test -n \"$plan_pin\" && printf '%s\\n' \"$input\" | grep -F " + codexShellLiteral(report.Observations[0].Expected) + " >/dev/null\n")
		}
		commands.WriteString(specializedFixtureScript(t, report, thread, output, 0, "") + ";;\n")
	}
	commands.WriteString("*) exit 13 ;;\nesac\n")
	f.cfg.nativeCodexPath = nativeFixturePath(t, commands.String())
	cancel, done := start(t, f.cfg)
	t.Cleanup(func() {
		if done != nil {
			cancel()
			stopped(t, done)
		}
	})
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	deadline := time.Now().Add(25 * time.Second)
	var complete bool
	for time.Now().Before(deadline) {
		status, err := client.NativeStatus(t.Context(), f.owner, f.task.ID)
		check(t, err)
		if len(status.Candidates) == 2+len(kinds) {
			complete = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !complete {
		inbox, err := client.ListInboxEntries(t.Context(), f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
		check(t, err)
		t.Fatalf("expected baseline, correctness and all five specialized runs: %+v", inbox)
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		current, err := client.GetTask(t.Context(), f.owner, f.task.ID)
		check(t, err)
		f.publication.mu.Lock()
		delivered := len(f.publication.comments) == 1 && len(f.publication.reviews) == 1
		f.publication.mu.Unlock()
		if current.Phase == tracking.PhaseShip && delivered {
			inbox, err := client.ListInboxEntries(t.Context(), f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
			check(t, err)
			confirmed := 0
			for _, entry := range inbox.Items {
				if entry.Kind == tracking.InboxNotification && entry.TaskID == f.task.ID &&
					strings.Contains(entry.Message, "confirmed for head "+f.head) {
					confirmed++
				}
			}
			if confirmed == 2 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	stopped(t, done)
	done = nil
	db, err := store.Open(filepath.Join(f.cfg.DataDir, dbName))
	check(t, err)
	defer func() { check(t, db.Close()) }()
	local := tracking.NewLocal(db, nil)
	baseline, err := local.LatestQABaseline(f.owner, f.task.ID)
	check(t, err)
	correct, err := local.LatestQACorrectness(f.owner, f.task.ID)
	check(t, err)
	var scope, plan, api tracking.QABaseline
	for _, kind := range kinds {
		row, err := local.LatestQASpecialized(f.owner, f.task.ID, kind)
		check(t, err)
		if row.Outcome != tracking.QACorrectnessPass || row.BaselineRun != baseline.RunID || row.BaselineReport != baseline.Report ||
			row.Subject != baseline.Subject || row.Specialized.Correctness != qaStageReference(correct) || row.Route.Model != "fixture-"+string(kind) {
			t.Fatalf("%s lost terminal evidence, exact subject or explicit route: %+v", kind, row)
		}
		switch kind {
		case tracking.QAApplicability:
			scope = row
			if row.RequiredFacets != tracking.QAFacetUI|tracking.QAFacetAPI|tracking.QAFacetBackground {
				t.Fatalf("applicability did not persist all required facets: %+v", row)
			}
		case tracking.QAUIPlan:
			plan = row
		case tracking.QAAPI:
			api = row
		case tracking.QAUIExecute:
			if row.Specialized.UIPlan != qaStageReference(plan) || row.RunID == plan.RunID {
				t.Fatalf("UI execution did not consume the distinct pinned plan: %+v", row)
			}
		}
		if kind != tracking.QAApplicability && row.Specialized.Applicability != qaStageReference(scope) {
			t.Fatalf("procedure did not consume the exact applicability decision: %+v", row)
		}
	}
	launches, err := os.ReadFile(marker)
	check(t, err)
	workspaces := make(map[string]bool)
	for i, line := range strings.Split(strings.TrimSpace(string(launches)), "\n") {
		kind, workspace, _ := strings.Cut(line, " ")
		if i >= len(kinds) || kind != string(kinds[i]) || workspaces[workspace] ||
			!strings.HasPrefix(workspace, filepath.Join(f.cfg.DataDir, workspaceDirectory)+string(os.PathSeparator)) {
			t.Fatalf("unexpected stage execution order or workspace: %s", launches)
		}
		workspaces[workspace] = true
	}
	task, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	if task.Phase != tracking.PhaseShip || task.Status != tracking.StatusWaitingForUser || task.Revision != f.task.Revision+2 ||
		task.DecisionVersion != 0 || len(workspaces) != 5 || fixtureGit(t, f.repo, "rev-parse", "HEAD") != f.commit {
		t.Fatalf("fully verified QA should advance to Ship without changing contributor source or adding a model run: %+v, %s", task, launches)
	}
	resources, err := NewResources(local, f.cfg.DataDir)
	check(t, err)
	owned, err := resources.Get(f.owner, api.RunID)
	check(t, err)
	if _, err := os.Stat(filepath.Join(owned.Worktree, "shipit_api_fixture.go")); !os.IsNotExist(err) {
		t.Fatalf("foreground fixture did not clean its generated source: %v", err)
	}
	released, err := resources.Release(t.Context(), f.owner, api.RunID)
	check(t, err)
	if released.State != tracking.ResourcesReleased {
		t.Fatalf("positively stopped QA fixture could not release its owned worktree: %+v", released)
	}
	if _, err := os.Stat(owned.Worktree); !os.IsNotExist(err) {
		t.Fatalf("released QA worktree is still present: %v", err)
	}
	if _, err := os.Stat(f.repo); err != nil {
		t.Fatalf("owned QA cleanup affected the contributor repository: %v", err)
	}
	verdicts, err := local.ListQAVerdicts(tracking.PageRequest{})
	check(t, err)
	if len(verdicts.Items) != 1 || verdicts.Items[0].Outcome != tracking.QAVerdictPass ||
		verdicts.Items[0].Attempt.Baseline != baseline || verdicts.Items[0].Attempt.Correctness != correct {
		t.Fatalf("expected one immutable combined verdict with the actual stage evidence: %+v", verdicts)
	}
	for _, kind := range []scm.PublicationKind{scm.PublishReport, scm.PublishReview} {
		intent := verdicts.Items[0].Publication(kind)
		delivery, err := local.GetQADelivery(intent.ID)
		check(t, err)
		if delivery.Result.Status != publication.Confirmed || delivery.Result.Receipt.Head != intent.Head ||
			delivery.Result.Receipt.AuthorID != 71 || delivery.Result.Receipt.PullID != intent.PullID {
			t.Fatalf("actual %s receipt was not retained: %+v", kind, delivery)
		}
	}
	f.publication.mu.Lock()
	defer f.publication.mu.Unlock()
	if len(f.publication.comments) != 1 || len(f.publication.reviews) != 1 {
		t.Fatalf("expected one report despite a lost response and one approval, got %d reports and %d reviews",
			len(f.publication.comments), len(f.publication.reviews))
	}
	report := f.publication.comments[0]["body"].(string)
	if !strings.Contains(report, "PASS") || !strings.Contains(report, f.head) || !strings.Contains(report, f.commit) ||
		!strings.Contains(report, "AGENTS.md") || strings.Contains(report, qaFixtureToken) ||
		f.publication.reviews[0]["commit_id"] != f.head {
		t.Fatalf("publication lost exact review context or source evidence: %q", report)
	}
	t.Log("verified five owned synthetic procedure runs and their independent evidence chain, a combined PASS and exact report and approval receipts")
}

func specializedWorkerFixture(t *testing.T, kinds ...tracking.QASpecializedKind) (qaDaemonFixture, qaBaselineWorker, tracking.QABaseline, tracking.QABaseline) {
	t.Helper()
	f, w, baseline := correctnessFixture(t, correctnessFixtureReport)
	report := fixtureCorrectnessReport(f.head, f.commit, baseline.RunID)
	w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"/bin/cat >/dev/null\nprintf '%s' "+
		codexShellLiteral(correctnessFixtureAnswer(t, report, correctnessFixtureThread))+"\n")
	var group sync.WaitGroup
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	review, err := w.runner.resources.local.LatestQACorrectness(f.owner, f.task.ID)
	check(t, err)
	if review.Outcome != tracking.QACorrectnessPass {
		t.Fatalf("independent review did not pass: %+v", review)
	}
	enableSpecializedFixture(t, f, kinds...)
	return f, w, baseline, review
}

func runSpecializedFixture(t *testing.T, w *qaBaselineWorker, f qaDaemonFixture, kind tracking.QASpecializedKind, report qaSpecializedReport,
	thread, output string, exit int, mode, prelude string) tracking.QABaseline {
	t.Helper()
	w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"input=$(/bin/cat)\n"+
		specializedFixtureExtractPins+prelude+specializedFixtureScript(t, report, thread, output, exit, mode))
	var group sync.WaitGroup
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	row, err := w.runner.resources.local.LatestQASpecialized(f.owner, f.task.ID, kind)
	check(t, err)
	if row.RunID == "" {
		t.Fatalf("expected %s specialized run", kind)
	}
	return row
}

func readSpecializedFixtureEvidence(t *testing.T, w qaBaselineWorker, task tracking.Task, row tracking.QABaseline) qaSpecializedEvidence {
	t.Helper()
	body, err := w.pinnedQABody(t.Context(), task, qaStageReference(row))
	check(t, err)
	evidence, err := parseSpecializedEvidence(row, body)
	check(t, err)
	if evidence.Outcome != row.Outcome || evidence.Raw == nil {
		t.Fatalf("normalized and native evidence did not match the terminal row: %+v %+v", evidence, row)
	}
	return evidence
}

func TestQASpecializedApplicabilityOutcomes(t *testing.T) {
	for _, fault := range []string{"unknown", "material uncertainty", "unrelated path", "missing changed paths", "missing citation", "invalid source",
		"unsafe changed path", "wrong subject", "missing facet", "missing uncertainty", "new upstream head", "native conversation reuse", "tracked source edited",
		"invalid native result", "unavailable upstream", "new human decision", "artifact damaged after launch", "report without facets", "invalid JSON"} {
		t.Run(fault, func(t *testing.T) {
			f, w, baseline, review := specializedWorkerFixture(t, tracking.QAApplicability)
			report := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, review.RunID)
			local := w.runner.resources.local
			before, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			thread, prelude := specializedThread, ""
			switch fault {
			case "unknown":
				report.Facets = fixtureSpecializedFacets("unknown", "not_applicable", "required")
			case "material uncertainty":
				gap := "The scope of the UI fallback remains uncertain"
				report.Facets.UI.Uncertainty = &gap
			case "unrelated path":
				report.Facets.UI.ChangedPaths = []string{"wrong"}
			case "missing changed paths":
				report.Facets.UI.ChangedPaths = []string{}
			case "missing citation":
				report.Facets.UI.Sources[0].Line = 999
			case "invalid source":
				report.Facets.UI.Sources[0].Revision = "detached"
			case "unsafe changed path":
				report.Facets.UI.ChangedPaths = []string{"/etc/passwd"}
			case "wrong subject":
				report.CorrectnessRun = baseline.RunID
			case "missing facet":
				report.Facets.API = qaFacetDecision{}
			case "report without facets":
				report.Facets = nil
			case "invalid JSON":
				event := qaJSON(t, map[string]any{"type": "item.completed", "item": map[string]any{
					"type": "agent_message", "id": "malformed", "text": "invalid json",
				}})
				raw := strings.Replace(codexFixtureStart, codexFixtureThread, thread, 1) + event + "\n" + codexFixtureComplete
				prelude = "printf '%s' " + codexShellLiteral(raw) + "\nexit 0\n"
			case "missing uncertainty":
				report.Facets.API.Uncertainty = nil
			case "new upstream head":
				prelude = "printf 'head' >" + codexShellLiteral(f.changed) + "\n"
			case "unavailable upstream":
				prelude = "printf 'unavailable' >" + codexShellLiteral(f.changed) + "\n"
			case "native conversation reuse":
				thread = correctnessFixtureThread
			case "tracked source edited":
				prelude = "printf 'modified' >payload\n"
			case "invalid native result":
				prelude = "exit 9\n"
			case "new human decision":
				marker := filepath.Join(t.TempDir(), "specialized wait")
				resume := filepath.Join(t.TempDir(), "specialized resume")
				prelude = "touch " + codexShellLiteral(marker) + "\nwhile ! test -f " + codexShellLiteral(resume) + "; do sleep 0.01; done\n"
				done := make(chan struct{})
				go func() {
					defer close(done)
					for i := 0; i < 400; i++ {
						if _, err := os.Stat(marker); err == nil {
							_, _, err := local.RecordHumanDecision(f.owner, f.task.ID, before.Revision,
								tracking.DecisionInput{Action: tracking.Stop, Actor: "operator", PR: before.PR})
							if err != nil {
								t.Error(err)
							}
							if err := os.WriteFile(resume, []byte("continue"), 0600); err != nil {
								t.Error(err)
							}
							return
						}
						time.Sleep(10 * time.Millisecond)
					}
					t.Error("native stage did not cross its launch barrier")
				}()
				t.Cleanup(func() { <-done })
			case "artifact damaged after launch":
				paths, err := filepath.Glob(filepath.Join(f.cfg.DataDir, "artifacts", "*."+string(review.Report.ID)+".*"))
				check(t, err)
				if len(paths) != 1 {
					t.Fatalf("expected one independent report path: %v", paths)
				}
				prelude = "printf 'tampered' >" + codexShellLiteral(paths[0]) + "\n"
			}
			row := runSpecializedFixture(t, &w, f, tracking.QAApplicability, report, thread, "", 0, "", prelude)
			outcome := tracking.QABaselineIncomplete
			if fault == "new upstream head" || fault == "new human decision" {
				outcome = tracking.QABaselineSuperseded
			}
			if row.Outcome != outcome || row.RequiredFacets != 0 {
				t.Fatalf("uncertain applicability authorized downstream reviews: %+v", row)
			}
			current, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			if fault == "new human decision" {
				if !current.Stopped || current.DecisionVersion != 1 || current.Status != tracking.StatusBlocked {
					t.Fatalf("newer human stop was overwritten: %+v", current)
				}
				return
			}
			if current.Phase != tracking.PhaseQA || current.Status != tracking.StatusFailed || current.PR != before.PR {
				t.Fatalf("incomplete stage changed wrong QA subject or state: %+v", current)
			}
			if fault != "invalid native result" && fault != "new upstream head" {
				evidence := readSpecializedFixtureEvidence(t, w, current, row)
				if len(evidence.Gaps) == 0 {
					t.Fatalf("incomplete applicability lost its explanation: %+v", evidence)
				}
			}
			inbox, err := local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
			check(t, err)
			if len(inbox.Items) != 1 || inbox.Items[0].TaskID != f.task.ID || inbox.Items[0].ActionHint == "" {
				t.Fatalf("material applicability gap lacks inbox action: %+v", inbox)
			}
		})
	}
}

func TestQASpecializedFacetGapsAndDynamicEvidence(t *testing.T) {
	for _, fault := range []string{"unavailable plan", "bad plan source", "invalid plan method", "empty plan", "duplicate scenario",
		"unexecuted", "wrong UI plan", "wrong scenario", "wrong expectation", "wrong command", "truncated receipt", "source only UI",
		"dynamic finding", "wrong exit", "missing dimension", "unsupported runtime", "missing matching output", "outside scope only", "invalid observation",
		"dynamic observation without receipt", "empty expected observation", "source finding", "reported gap", "duplicate observation", "extra facet fields"} {
		t.Run(fault, func(t *testing.T) {
			f, w, baseline, review := specializedWorkerFixture(t, tracking.QAApplicability, tracking.QAUIPlan, tracking.QAUIExecute, tracking.QAAPI)
			local := w.runner.resources.local
			assessment := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, review.RunID)
			kind := tracking.QAUIExecute
			switch fault {
			case "unavailable plan", "bad plan source", "invalid plan method", "empty plan", "duplicate scenario":
				assessment.Facets = fixtureSpecializedFacets("required", "not_applicable", "not_applicable")
				kind = tracking.QAUIPlan
			case "unexecuted", "wrong UI plan", "wrong scenario", "wrong expectation", "wrong command", "truncated receipt", "source only UI":
				assessment.Facets = fixtureSpecializedFacets("required", "not_applicable", "not_applicable")
			default:
				assessment.Facets = fixtureSpecializedFacets("not_applicable", "required", "not_applicable")
				kind = tracking.QAAPI
			}
			scope := runSpecializedFixture(t, &w, f, tracking.QAApplicability, assessment, specializedThread, "", 0, "", "")
			if scope.Outcome != tracking.QACorrectnessPass {
				t.Fatalf("invalid applicability fixture: %+v", scope)
			}
			if kind == tracking.QAUIExecute {
				plan := fixtureSpecializedReport(f, tracking.QAUIPlan, baseline.RunID, review.RunID)
				row := runSpecializedFixture(t, &w, f, tracking.QAUIPlan, plan, "7d640589-9b5e-4278-a39b-506787297c20", "", 0, "", "")
				if row.Outcome != tracking.QACorrectnessPass {
					t.Fatalf("invalid UI planning fixture: %+v", row)
				}
			}
			report := fixtureSpecializedReport(f, kind, baseline.RunID, review.RunID)
			outcome := tracking.QABaselineIncomplete
			output, exit, mode := "contributor payload\n", 0, ""
			switch fault {
			case "unavailable plan":
				report.Scenarios[0].Method, report.Scenarios[0].Command, report.Scenarios[0].Gap = "unavailable", "", "The repository browser is absent"
			case "bad plan source":
				report.Scenarios[0].Source.Line = 789
			case "invalid plan method":
				report.Scenarios[0].Method = "shared_browser"
			case "empty plan":
				report.Scenarios = nil
			case "duplicate scenario":
				report.Scenarios = append(report.Scenarios, report.Scenarios[0])
			case "unexecuted", "source only UI":
				report.Review.Checks, report.Runtime = []correctnessCheck{}, nil
				report.Observations[0].Basis, report.Observations[0].ToolID = "unexecuted", ""
				report.Observations[0].Observed, report.Observations[0].Gap = "", "Browser fixture could not start"
				if fault == "source only UI" {
					report.Observations[0].Basis, report.Observations[0].Observed, report.Observations[0].Gap = "source", "Only inspected source", ""
				}
			case "wrong UI plan":
				report.UIPlanRun = scope.RunID
			case "wrong scenario":
				report.Observations[0].ID = "not-planned"
				report.Observations = append(report.Observations, qaSpecializedObservation{ID: "also-not-planned", Source: fixtureSpecializedSource(),
					Expected: "An extra expectation", Basis: "unexecuted", Gap: "An extra gap"})
			case "wrong expectation":
				report.Observations[0].Expected = "A different requirement"
			case "wrong command":
				report.Review.Checks[0].Command = "cat payload"
			case "truncated receipt":
				mode = "truncated"
			case "missing dimension":
				report.Observations = report.Observations[:2]
			case "outside scope only":
				for i := range report.Observations {
					report.Observations[i].Basis = "outside_scope"
				}
			case "invalid observation":
				report.Observations[0].Basis = "future"
			case "empty expected observation":
				report.Observations[0].Expected = ""
			case "dynamic observation without receipt":
				report.Observations[0].Basis, report.Observations[0].ToolID = "dynamic", "unknown"
			case "source finding":
				report.Review.Findings = []correctnessFinding{fixtureFinding("source")}
				outcome = tracking.QACorrectnessFindings
			case "reported gap":
				report.Review.Gaps = []string{"An applicable service was unavailable"}
			case "duplicate observation":
				report.Observations = append(report.Observations, report.Observations[0])
			case "extra facet fields":
				report.Facets = fixtureSpecializedFacets("required", "required", "required")
			case "dynamic finding", "wrong exit", "unsupported runtime", "missing matching output":
				output, exit = "", 3
				expectedExit := 3
				excerpt := ""
				if fault == "wrong exit" {
					expectedExit = 0
				}
				if fault == "missing matching output" {
					excerpt = "not emitted"
				}
				report.Review.Checks = []correctnessCheck{{Command: "sh fail-check", ToolID: "reproduction", ExpectedExit: &expectedExit,
					Observation: "The isolated fixture returned an expected nonzero code", OutputExcerpt: excerpt}}
				finding := fixtureFinding("dynamic")
				finding.ToolID = "reproduction"
				report.Review.Findings = []correctnessFinding{finding}
				report.Observations[0].Basis, report.Observations[0].ToolID = "dynamic", finding.ToolID
				report.Runtime = &qaFixtureScope{Method: qaFixtureMethod, Fixtures: "Owned checkout", Ports: "none", Artifacts: "native_output", Cleanup: "Foreground fixture exits"}
				if fault == "dynamic finding" {
					outcome = tracking.QACorrectnessFindings
				}
				if fault == "unsupported runtime" {
					report.Runtime.Ports = "existing_listener"
				}
			}
			row := runSpecializedFixture(t, &w, f, kind, report, "7d640589-9b5e-4278-a39b-506787297c30", output, exit, mode, "")
			if row.Outcome != outcome {
				t.Fatalf("expected terminal %s for %s, got %+v", outcome, kind, row)
			}
			task, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			if task.Status != tracking.StatusFailed || task.Phase != tracking.PhaseQA {
				t.Fatalf("facet failure advanced or retried QA: %+v", task)
			}
			evidence := readSpecializedFixtureEvidence(t, w, task, row)
			if fault == "unexecuted" && (evidence.Report == nil || evidence.Report.Observations[0].Basis != "unexecuted") ||
				fault == "unavailable plan" && (evidence.Report == nil || evidence.Report.Scenarios[0].Gap == "") {
				t.Fatalf("UI evidence omitted unresolved planned scenario: %+v", evidence)
			}
			if fault == "dynamic finding" {
				if len(evidence.Receipts) != 1 || evidence.Receipts[0].ExitCode == nil || *evidence.Receipts[0].ExitCode != 3 ||
					len(evidence.SupportedFindingIndices) != 1 {
					t.Fatalf("expected nonzero reproduction and finding support were lost: %+v", evidence)
				}
				inbox, err := local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
				check(t, err)
				if len(inbox.Items) != 1 || inbox.Items[0].Kind != tracking.InboxFindings || len(inbox.Items[0].Artifacts) < 2 {
					t.Fatalf("finding did not retain normalized and native evidence in inbox: %+v", inbox)
				}
				current, decision, err := local.RecordHumanDecision(f.owner, f.task.ID, task.Revision,
					tracking.DecisionInput{Action: tracking.RetryQA, Actor: "operator", PR: task.PR})
				check(t, err)
				if current.Status != tracking.StatusQueued || decision.Version != 1 {
					t.Fatalf("same-head retry did not create a new QA decision: %+v", current)
				}
				var group sync.WaitGroup
				w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+strings.ReplaceAll(
					qaCodexCheck(t, f.head, "make check", "success", "", ""), codexFixtureThread, "7d640589-9b5e-4278-a39b-506787297c31"))
				check(t, w.schedule(t.Context(), &group))
				group.Wait()
				next, err := local.LatestQABaseline(f.owner, f.task.ID)
				check(t, err)
				if next.RunID == baseline.RunID || next.Outcome != tracking.QABaselineSucceeded || next.DecisionVersion != 1 {
					t.Fatalf("explicit retry reused stale baseline: %+v", next)
				}
			}
		})
	}
}

func TestQASpecializedPreparationNotices(t *testing.T) {
	for _, fault := range []string{"no applicability route", "no UI route", "provider", "base drift", "damaged baseline", "damaged correctness",
		"damaged applicability", "damaged UI plan", "damaged requirement", "damaged recovered notice"} {
		t.Run(fault, func(t *testing.T) {
			kinds := []tracking.QASpecializedKind{tracking.QAApplicability, tracking.QAUIPlan, tracking.QAUIExecute}
			if fault == "no applicability route" {
				kinds = nil
			} else if fault == "no UI route" {
				kinds = kinds[:1]
			}
			f, w, baseline, review := specializedWorkerFixture(t, kinds...)
			local := w.runner.resources.local
			kind := tracking.QAApplicability
			switch fault {
			case "no UI route", "damaged applicability", "damaged UI plan":
				report := fixtureSpecializedReport(f, kind, baseline.RunID, review.RunID)
				row := runSpecializedFixture(t, &w, f, kind, report, specializedThread, "", 0, "", "")
				kind = tracking.QAUIPlan
				if fault == "damaged applicability" {
					damageSpecializedArtifact(t, f, row.Report)
				}
				if fault == "damaged UI plan" {
					plan := fixtureSpecializedReport(f, kind, baseline.RunID, review.RunID)
					row := runSpecializedFixture(t, &w, f, kind, plan, "7d640589-9b5e-4278-a39b-506787297c20", "", 0, "", "")
					damageSpecializedArtifact(t, f, row.Report)
					kind = tracking.QAUIExecute
				}
			case "provider":
				w.cfg.nativeCodexPath = filepath.Join(t.TempDir(), "missing-native-adapter")
			case "base drift":
				check(t, os.WriteFile(f.changed, []byte("base"), 0600))
			case "damaged baseline":
				damageSpecializedArtifact(t, f, baseline.Report)
			case "damaged correctness":
				damageSpecializedArtifact(t, f, review.Report)
			case "damaged requirement":
				active, err := local.GetTask(f.owner, f.task.ID)
				check(t, err)
				spec := review.QABaselineSpec
				spec.Plan = tracking.PlanVersion{ArtifactID: tracking.ArtifactID(strings.Repeat("e", 32)), Version: 1}
				_, err = w.qaRequirements(t.Context(), active, spec)
				check(t, err)
				_, _, err = w.specializedInputs(t.Context(), active, review.QABaselineSpec, kind, correctnessFixtureReport)
				resourceError(t, err, tracking.ErrQATaskPrerequisite)
				return
			case "damaged recovered notice":
				qaDamage(t, w, "execution.investigation_prerequisites", string(f.owner)+"/qa/"+string(f.task.ID)+"/qa_applicability_route", []byte("{}"))
			}
			var group sync.WaitGroup
			err := w.schedule(t.Context(), &group)
			group.Wait()
			if fault == "damaged recovered notice" {
				resourceError(t, err, store.ErrCorrupt)
				return
			}
			check(t, err)
			row, err := local.LatestQASpecialized(f.owner, f.task.ID, kind)
			check(t, err)
			if row.RunID != "" {
				t.Fatalf("specialized prerequisite failure fabricated an agent attempt: %+v", row)
			}
			task, err := local.GetTask(f.owner, f.task.ID)
			check(t, err)
			inbox, err := local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
			check(t, err)
			if task.Status != tracking.StatusRunning || task.Phase != tracking.PhaseQA || len(inbox.Items) != 1 ||
				inbox.Items[0].TaskID != task.ID || !strings.Contains(inbox.Items[0].ActionHint, "roles.qa_"+string(kind)) {
				t.Fatalf("missing specialized capability was silently classified: %+v %+v", task, inbox)
			}
		})
	}
}

func damageSpecializedArtifact(t *testing.T, f qaDaemonFixture, report tracking.InboxArtifactRef) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(f.cfg.DataDir, "artifacts", "*."+string(report.ID)+".*"))
	check(t, err)
	if len(paths) != 1 {
		t.Fatalf("expected one exact artifact file: %v", paths)
	}
	check(t, os.WriteFile(paths[0], []byte("artifact integrity failure"), 0600))
}

func TestQASpecializedGitChangeBasis(t *testing.T) {
	f := newResourceFixture(t)
	fixtureGit(t, f.repo, "checkout", "-b", "head")
	check(t, os.WriteFile(filepath.Join(f.repo, "binary"), []byte{0, 1, 2}, 0600))
	fixtureGit(t, f.repo, "add", "binary")
	fixtureGit(t, f.repo, "rm", "payload")
	fixtureGit(t, f.repo, "commit", "-m", "delete a text file and add binary fixture")
	head := fixtureGit(t, f.repo, "rev-parse", "HEAD")
	fixtureGit(t, f.repo, "checkout", "fixture")
	check(t, os.WriteFile(filepath.Join(f.repo, "base-only"), []byte("Only the base changed this file\n"), 0600))
	fixtureGit(t, f.repo, "add", "base-only")
	fixtureGit(t, f.repo, "commit", "-m", "independent base change")
	base := fixtureGit(t, f.repo, "rev-parse", "HEAD")
	subject := tracking.QAPullSubject{}
	subject.Head.SHA, subject.Base.SHA = head, base
	git := buildGit{dir: f.repo}
	basis := git.qaChangeBasis(t.Context(), subject)
	if basis.MergeBase != f.commit || basis.Gap != "" || strings.Join(basis.Paths, ",") != "binary,payload" {
		t.Fatalf("change basis needs verified merge base and changed identities: %+v", basis)
	}
	facets := fixtureSpecializedFacets("not_applicable", "not_applicable", "not_applicable")
	for _, facet := range []*qaFacetDecision{&facets.UI, &facets.API, &facets.Background} {
		facet.ChangedPaths = []string{"binary", "payload"}
		facet.Sources[0].Revision = "base"
	}
	evidence := qaSpecializedEvidence{Subject: subject, Change: basis, Report: &qaSpecializedReport{Facets: facets}}
	evidence.verifyApplicability(t.Context(), git)
	if len(evidence.Gaps) != 0 {
		t.Fatalf("deleted and binary changed paths could not cite valid base context: %+v", evidence.Gaps)
	}
	empty := subject
	empty.Head.SHA = base
	basis = git.qaChangeBasis(t.Context(), empty)
	if basis.Gap != "" || basis.Paths == nil || len(basis.Paths) != 0 {
		t.Fatalf("known empty change was not distinguished: %+v", basis)
	}
	for _, facet := range []*qaFacetDecision{&facets.UI, &facets.API, &facets.Background} {
		facet.ChangedPaths = []string{}
	}
	evidence.Subject, evidence.Change = empty, basis
	evidence.verifyApplicability(t.Context(), git)
	if len(evidence.Gaps) != 0 {
		t.Fatalf("verified empty diff failed the scope evidence check: %+v", evidence.Gaps)
	}
	damaged := subject
	damaged.Base.SHA = strings.Repeat("e", 40)
	if gap := git.qaChangeBasis(t.Context(), damaged); gap.Gap == "" || gap.Paths != nil {
		t.Fatalf("missing history was mistaken for an empty change: %+v", gap)
	}
	evidence.Change = git.qaChangeBasis(t.Context(), damaged)
	evidence.verifyApplicability(t.Context(), git)
	if len(evidence.Gaps) != 1 || evidence.Gaps[0] != evidence.Change.Gap {
		t.Fatalf("missing Git history was omitted from applicability gaps: %+v", evidence)
	}
	fixtureGit(t, f.repo, "checkout", "head")
	check(t, os.WriteFile(filepath.Join(f.repo, "control\tcharacter"), []byte("literal path"), 0600))
	fixtureGit(t, f.repo, "add", "--", "control\tcharacter")
	fixtureGit(t, f.repo, "commit", "-m", "unsupported path for the bounded report")
	subject.Head.SHA = fixtureGit(t, f.repo, "rev-parse", "HEAD")
	if gap := git.qaChangeBasis(t.Context(), subject); gap.Gap == "" {
		t.Fatalf("unsupported changed path was silently ignored: %+v", gap)
	}
	for i := range 75 {
		name := fmt.Sprintf("%03d-%s", i, strings.Repeat("a", 225))
		check(t, os.WriteFile(filepath.Join(f.repo, name), []byte("fixture"), 0600))
	}
	fixtureGit(t, f.repo, "add", ".")
	fixtureGit(t, f.repo, "commit", "-m", "changes exceed the bounded inventory")
	subject.Head.SHA = fixtureGit(t, f.repo, "rev-parse", "HEAD")
	if gap := git.qaChangeBasis(t.Context(), subject); !strings.Contains(gap.Gap, "evidence limit") || len(gap.Paths) != 0 {
		t.Fatalf("oversized inventory was treated as complete: %+v", gap)
	}
}

func TestQASpecializedReconciliationDoesNotRelaunch(t *testing.T) {
	for _, fault := range []string{"prepared", "unproven stop", "persisted evidence", "damaged persisted evidence", "malformed persisted evidence", "wrong artifact provenance", "damaged index", "prerequisite before launch",
		"no raw output", "canceled collection", "known credential in content", "artifact write conflict"} {
		t.Run(fault, func(t *testing.T) {
			f, w, baseline, review := specializedWorkerFixture(t, tracking.QAApplicability)
			local := w.runner.resources.local
			report := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, review.RunID)
			w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"input=$(/bin/cat)\n"+
				specializedFixtureExtractPins+specializedFixtureScript(t, report, specializedThread, "", 0, ""))
			settings, err := config.Load(f.cfg.ConfigFile)
			check(t, err)
			selection, _ := settings.Project(f.owner)
			reservations := local.Reservations(settings)
			var offer qaBaselineOffer
			claim, ok, err := reservations.SelectQAProcedures(f.owner, nil, func(task tracking.Task, kind tracking.QASpecializedKind) error {
				if kind != tracking.QAApplicability {
					t.Fatalf("unexpected restart stage %s", kind)
				}
				offer, err = w.prepareProcedure(t.Context(), settings, selection.Roles["qa_applicability"], task, kind)
				return err
			})
			check(t, err)
			if !ok {
				t.Fatal("missing specialized reservation")
			}
			run, err := local.BindQABaseline(claim, offer.spec)
			check(t, err)
			var ref tracking.InboxArtifactRef
			switch fault {
			case "prerequisite before launch":
				damageSpecializedArtifact(t, f, review.Report)
				check(t, w.execute(t.Context(), run, offer))
				current, err := local.GetRun(f.owner, run.ID)
				check(t, err)
				if current.State != tracking.RunPrepared {
					t.Fatalf("unverifiable prerequisite acquired launch authority: %+v", current)
				}
			case "persisted evidence", "damaged persisted evidence", "malformed persisted evidence", "wrong artifact provenance", "unproven stop",
				"no raw output", "canceled collection", "known credential in content", "artifact write conflict":
				identity := project.Identity{ID: f.owner, CommonDir: offer.spec.Repository.CommonDir}
				bundle, err := w.runner.resources.acquireSource(t.Context(), identity, run.ID, f.head, nil)
				check(t, err)
				if fault == "unproven stop" {
					resource, err := local.GetRunResources(f.owner, run.ID)
					check(t, err)
					_, _, err = local.RecordHarnessLaunch(f.owner, run.ID, run.Revision, resource.Revision, "codex", nil)
					check(t, err)
					break
				}
				git, err := openOwnedRemoteGit(t.Context(), f.cfg.DataDir, w.cfg.BuildTransport, offer.spec.Repository.CommonDir,
					offer.spec.Subject.Pull.Repository, qaFixtureToken)
				check(t, err)
				defer git.close()
				check(t, git.fetchQASubject(t.Context(), offer.spec.Subject))
				execution, err := w.runner.Execute(t.Context(), f.owner, run.ID, run.Revision, offer.invocation, nil)
				check(t, err)
				run.HarnessAdapter = execution.Adapter
				ctx := t.Context()
				change := git.qaChangeBasis(ctx, offer.spec.Subject)
				switch fault {
				case "no raw output":
					execution.Completion.Stdout = tracking.HarnessOutput{Unavailable: true}
				case "canceled collection":
					canceled, cancel := context.WithCancel(ctx)
					cancel()
					ctx = canceled
				case "known credential in content":
					offer.connection.token = "ObservedAfter"
				case "artifact write conflict", "malformed persisted evidence":
					_, err := w.runner.artifacts.WriteQABaselineEvidence(run, []byte("{\"Report\":{}}"))
					check(t, err)
				case "wrong artifact provenance":
					_, err := w.runner.artifacts.WriteBuildEvidence(run, []byte("incompatible run artifact"))
					check(t, err)
				}
				if fault == "malformed persisted evidence" || fault == "wrong artifact provenance" {
					break
				}
				result, err := w.collectSpecialized(ctx, run, offer, bundle, execution, git, change)
				switch fault {
				case "canceled collection":
					resourceError(t, err, context.Canceled)
					return
				case "artifact write conflict":
					resourceError(t, err, store.ErrCorrupt)
					return
				case "known credential in content":
					check(t, err)
					if result.Outcome != tracking.QABaselineIncomplete || result.Report != (tracking.InboxArtifactRef{}) {
						t.Fatalf("known credential reached normalized evidence: %+v", result)
					}
					return
				case "no raw output":
					check(t, err)
					if result.Outcome != tracking.QABaselineIncomplete || result.Report == (tracking.InboxArtifactRef{}) {
						t.Fatalf("missing raw output did not leave an honest gap: %+v", result)
					}
					return
				}
				check(t, err)
				if result.Outcome != tracking.QACorrectnessPass {
					t.Fatalf("the persisted pre-crash fixture should have verified evidence: %+v", result)
				}
				ref = result.Report
				if fault == "damaged persisted evidence" {
					damageSpecializedArtifact(t, f, ref)
					ref = tracking.InboxArtifactRef{}
				}
			case "damaged index":
				qaDamage(t, w, "execution.qa_applicability", string(run.ID), []byte("{}"))
			}
			w.cfg.nativeCodexPath = filepath.Join(t.TempDir(), "unavailable-native-on-restart")
			err = w.reconcile(t.Context())
			if fault == "damaged index" || fault == "wrong artifact provenance" {
				resourceError(t, err, store.ErrCorrupt)
				return
			}
			check(t, err)
			stage, err := local.LatestQASpecialized(f.owner, f.task.ID, tracking.QAApplicability)
			check(t, err)
			want := tracking.QABaselineIncomplete
			if fault == "unproven stop" {
				want = ""
				active, err := reservations.ActiveForTask(f.owner, f.task.ID)
				check(t, err)
				if active.ID != claim.ID {
					t.Fatalf("restart dropped uncertain process claim: %+v", active)
				}
			}
			if stage.RunID != run.ID || stage.Outcome != want || stage.Report != ref {
				t.Fatalf("restart re-launched, synthesized pass, or lost attempt evidence: %+v", stage)
			}
		})
	}
}

func TestQASpecializedStrictInputAndReportBounds(t *testing.T) {
	f, w, baseline, review := specializedWorkerFixture(t)
	active, err := w.runner.resources.local.GetTask(f.owner, f.task.ID)
	check(t, err)
	spec, _, err := w.specializedInputs(t.Context(), active, review.QABaselineSpec, tracking.QAApplicability, qaFixtureToken)
	check(t, err)
	if bad := (qaSpecializedInputs{Requirements: []byte("{")}).prompt(tracking.QAApplicability); bad != "" {
		t.Fatal("malformed requirement JSON reached the native prompt")
	}
	_, _, err = w.passedSpecializedEvidence(t.Context(), active, tracking.QAUIPlan)
	resourceError(t, err, errQAEvidence)
	_, err = w.pinnedQABody(t.Context(), active, tracking.QAStageRef{Run: review.RunID, Report: baseline.Report})
	resourceError(t, err, errQAEvidence)
	_, err = w.reverifySpecializedInputs(t.Context(), tracking.Run{ProjectID: f.owner, TaskID: tracking.TaskID(strings.Repeat("a", 32))}, qaBaselineOffer{})
	resourceError(t, err, tracking.ErrNotFound)
	_, err = parseSpecializedReport(strings.Repeat("x", maxQAReport+1), spec)
	resourceError(t, err, errQAEvidence)
	report := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, review.RunID)
	report.Facets = nil
	row := tracking.QABaseline{QABaselineSpec: spec}
	evidence := qaSpecializedEvidence{Subject: spec.Subject, Baseline: qaStageReference(baseline), Procedure: spec.Specialized,
		ObservedAfter: &spec.Subject, Report: &report, Outcome: tracking.QACorrectnessPass}
	body, err := json.Marshal(evidence)
	check(t, err)
	_, err = parseSpecializedEvidence(row, string(body))
	resourceError(t, err, errQAEvidence)
}
