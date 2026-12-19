package daemon

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func triggerParams(t *testing.T, value any) jsontext.Value {
	t.Helper()
	raw, err := json.Marshal(value)
	resourceOK(t, err)
	return jsontext.Value(raw)
}

func registerFixtureRepository(t *testing.T, f *resourceFixture) {
	t.Helper()
	tree, err := project.DiscoverWorktree(t.Context(), f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(tree.Identity)
	resourceOK(t, err)
}

func TestTriggerRunStartsManualRunWhileAutopilotIsOff(t *testing.T) {
	f := newResourceFixture(t)
	registerFixtureRepository(t, f)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	prompt := filepath.Join(dir, "prompt")
	resourceOK(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: inspect\ndescription: Synthetic skill\n---\nRead the card.\n"), 0600))
	resourceOK(t, os.WriteFile(cfg, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"off","retries":0}},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, f.owner)), 0600))
	synthetic := nativeFixturePath(t, autopilotCodexProbe+"cat > "+codexShellLiteral(prompt)+"\nprintf '%s' "+codexShellLiteral(autopilotCodexOutput("fixture"))+"\n")
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	var pending sync.WaitGroup
	s := phaseRuns{worker: autopilotWorker{Config{ConfigFile: cfg, nativeCodexPath: synthetic}, runner}, ctx: t.Context(), active: &pending}
	defer pending.Wait()
	view, err := resolveFlow(t.Context(), f.local, cfg, f.owner, "")
	resourceOK(t, err)
	if view.AutopilotLabel("intake") != "off" {
		t.Fatalf("fixture autopilot is not off: %q", view.AutopilotLabel("intake"))
	}
	card, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Manual card"})
	resourceOK(t, err)
	other, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Occupying card"})
	resourceOK(t, err)
	trigger := func(p phaseTriggerRequest) (any, errorCode) {
		return s.dispatch(t.Context(), request{Method: phaseTriggerMethod, Params: triggerParams(t, p)})
	}
	valid := phaseTriggerRequest{ProjectID: f.owner, Phase: "intake", TaskID: card.ID, Revision: card.Revision, Actor: "operator"}
	for _, bad := range []phaseTriggerRequest{
		{Phase: "intake", TaskID: card.ID, Revision: card.Revision, Actor: "operator"},
		{ProjectID: f.owner, Phase: "bad/name", TaskID: card.ID, Revision: card.Revision, Actor: "operator"},
		{ProjectID: f.owner, Phase: "intake", Revision: card.Revision, Actor: "operator"},
		{ProjectID: f.owner, Phase: "intake", TaskID: card.ID, Actor: "operator"},
		{ProjectID: f.owner, Phase: "intake", TaskID: card.ID, Revision: card.Revision},
	} {
		if _, code := trigger(bad); code != codeInvalidInput && code != codeInvalidRequest {
			t.Fatalf("invalid trigger %+v returned %q", bad, code)
		}
	}
	stale := valid
	stale.Revision++
	if _, code := trigger(stale); code != codeConflict {
		t.Fatalf("stale revision returned %q", code)
	}
	resourceOK(t, os.WriteFile(cfg, []byte("invalid"), 0600))
	if _, err := s.trigger(valid); err == nil {
		t.Fatal("invalid configuration admitted a trigger")
	}
	resourceOK(t, os.WriteFile(cfg, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","default":"off","retries":0}},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, f.owner)), 0600))
	unknown := valid
	unknown.ProjectID = project.ID(strings.Repeat("a", 64))
	if _, err := s.trigger(unknown); err == nil {
		t.Fatal("unknown project admitted a trigger")
	}
	occupied, _, err := f.local.TriggerAutopilot(view, "intake", other.ID, other.Revision, "operator")
	resourceOK(t, err)
	if result, code := trigger(valid); code != codePhaseCapacity || result != nil {
		t.Fatalf("full phase returned %q and %+v", code, result)
	}
	settings, err := config.Load(cfg)
	resourceOK(t, err)
	_, err = f.local.Reservations(settings).Release(f.owner, occupied.ID, occupied.Revision, "fixture")
	resourceOK(t, err)
	paused, err := f.local.PauseProjectExecution(f.owner, 1, "operator")
	resourceOK(t, err)
	if _, code := trigger(valid); code != codeConflict {
		t.Fatalf("paused execution returned %q", code)
	}
	_, err = f.local.EnableProjectExecution(f.owner, paused.Revision, "operator")
	resourceOK(t, err)

	result, code := trigger(valid)
	if code != "" {
		t.Fatalf("trigger refused: %q", code)
	}
	receipt := result.(PhaseRunReceipt)
	pending.Wait()
	run, err := f.local.GetRun(f.owner, receipt.RunID)
	resourceOK(t, err)
	current, err := f.local.GetTask(f.owner, card.ID)
	resourceOK(t, err)
	body, err := os.ReadFile(prompt)
	resourceOK(t, err)
	if !run.Manual || run.TaskID != card.ID || current.Status != tracking.StatusFailed ||
		current.FailedRuns != (tracking.RunCount{Runs: 1, Limit: 1}) ||
		!strings.Contains(string(body), string(card.ID)) || strings.Contains(string(body), "script_input") {
		t.Fatalf("manual run was not launched like an automatic run: %+v %+v %q", run, current, body)
	}
}

func TestRestartScriptStates(t *testing.T) {
	key := phaseScriptKey{phase: "intake"}
	spec := desiredScript{generation: scriptGeneration{revision: 1}}
	desired := map[phaseScriptKey]desiredScript{key: spec}
	states := map[phaseScriptKey]scriptState{}
	if _, err := restartScript(t.Context(), phaseScriptKey{phase: "other"}, states, desired); err != tracking.ErrConflict {
		t.Fatalf("undesired script restarted: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { <-ctx.Done(); close(done) }()
	states[key] = scriptState{attempt: &scriptAttempt{spec.generation, cancel, done, time.Now()}, delay: 8 * time.Second}
	stopped, err := restartScript(t.Context(), key, states, desired)
	if err != nil || !stopped || ctx.Err() == nil || states[key] != (scriptState{}) {
		t.Fatalf("running script was not stopped and reset: %t %v %+v", stopped, err, states[key])
	}
	states[key] = scriptState{delay: 32 * time.Second, next: time.Now().Add(32 * time.Second)}
	stopped, err = restartScript(t.Context(), key, states, desired)
	if err != nil || stopped || states[key] != (scriptState{}) {
		t.Fatalf("backoff was not cleared: %t %v %+v", stopped, err, states[key])
	}
	waiting, cancelWait := context.WithCancel(t.Context())
	cancelWait()
	states[key] = scriptState{attempt: &scriptAttempt{spec.generation, func() {}, make(chan struct{}), time.Now()}}
	if _, err := restartScript(waiting, key, states, desired); err == nil {
		t.Fatal("restart ignored a canceled request")
	}
}

func TestRunWatchersNowCountsAndRestartsIntervals(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	phase := phaseScriptKey{"owner", "check"}
	running := watcherKey{phase, 1, "running"}
	finished := watcherKey{phase, 1, "finished"}
	fresh := watcherKey{phase, 2, "finished"}
	elsewhere := watcherKey{phaseScriptKey{"owner", "other"}, 1, "finished"}
	spec := watcherSpec{interval: time.Hour}
	desired := map[watcherKey]watcherSpec{running: spec, finished: spec, fresh: spec, elsewhere: spec}
	closed := make(chan struct{})
	close(closed)
	states := map[watcherKey]watcherAttempt{
		running:  {spec, now.Add(time.Hour), func() {}, make(chan struct{})},
		finished: {spec, now.Add(30 * time.Minute), func() {}, closed},
	}
	one := runWatchersNow(states, desired, watcherRunRequest{key: phase, task: "finished"})
	if one != (WatcherRunReceipt{Started: 2}) || !states[finished].next.IsZero() {
		t.Fatalf("card run: %+v %+v", one, states[finished])
	}
	all := runWatchersNow(states, desired, watcherRunRequest{key: phase})
	if all != (WatcherRunReceipt{Started: 2, Running: 1}) {
		t.Fatalf("phase run: %+v", all)
	}
	var started []watcherKey
	reconcileWatchers(t.Context(), now, states, desired, func(_ context.Context, key watcherKey, _ watcherSpec) <-chan struct{} {
		started = append(started, key)
		return make(chan struct{})
	})
	if len(started) != 3 || !states[finished].next.Equal(now.Add(time.Hour)) || !states[fresh].next.Equal(now.Add(time.Hour)) {
		t.Fatalf("run-now did not start with a fresh interval: %v %+v", started, states)
	}
}

// fakePhaseHelper stands in for the daemon's script helper. It records each
// start and either exits at once or holds until the daemon closes control.
func fakePhaseHelper(t *testing.T, dir string) (string, string) {
	t.Helper()
	marker := filepath.Join(dir, "starts")
	helper := filepath.Join(dir, "helper")
	resourceOK(t, os.WriteFile(helper, []byte(fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "${SHIPIT_TASK_ID:-script}" >> %s
if [ -e %s ]; then printf '\001' >&5; exit 0; fi
cat <&3 >/dev/null
exit 1
`, codexShellLiteral(marker), codexShellLiteral(filepath.Join(dir, "exit-at-once")))), 0700))
	return helper, marker
}

func waitStarts(t *testing.T, marker string, want int) []string {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		data, _ := os.ReadFile(marker)
		lines := strings.Fields(string(data))
		if len(lines) == want {
			return lines
		}
		if len(lines) > want || time.Now().After(deadline) {
			t.Fatalf("got %d starts, want %d: %q", len(lines), want, data)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestScriptRestartRPC(t *testing.T) {
	f := newResourceFixture(t)
	registerFixtureRepository(t, f)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	resourceOK(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("synthetic"), 0600))
	resourceOK(t, os.WriteFile(filepath.Join(dir, "discover"), []byte("#!/bin/sh\nexit 0\n"), 0600))
	resourceOK(t, os.WriteFile(cfg, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","script":"discover","default":"on"}},{"name":"plain","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex"}},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, f.owner)), 0600))
	helper, marker := fakePhaseHelper(t, dir)
	host := localScriptHost
	host.executable = func() (string, error) { return helper, nil }
	var pending sync.WaitGroup
	s := phaseRuns{worker: autopilotWorker{Config{ConfigFile: cfg}, &Runner{resources: f.resources}}, ctx: t.Context(), active: &pending,
		restarts: make(chan scriptRestartRequest)}
	restart := func(phase string) (any, errorCode) {
		return s.dispatch(t.Context(), request{Method: scriptRestartMethod,
			Params: triggerParams(t, phaseScopeRequest{ProjectID: f.owner, Phase: phase, Actor: "operator"})})
	}
	for _, bad := range []string{`{"project_id":"x","phase":"intake","actor":"operator"}`,
		fmt.Sprintf(`{"project_id":%q,"phase":"intake","actor":""}`, f.owner),
		fmt.Sprintf(`{"project_id":%q,"phase":"intake","actor":"operator","task_id":%q}`, f.owner, strings.Repeat("a", 32))} {
		if _, code := s.dispatch(t.Context(), request{Method: scriptRestartMethod, Params: jsontext.Value(bad)}); code != codeInvalidInput && code != codeInvalidRequest {
			t.Fatalf("invalid restart %s returned %q", bad, code)
		}
	}
	for _, phase := range []string{"plain", "done", "missing"} {
		if _, code := restart(phase); code != codeInvalidInput {
			t.Fatalf("phase %s without a script returned %q", phase, code)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		s.worker.loopScripts(ctx, host, s.restarts)
	}()
	defer func() { cancel(); <-stopped }()
	waitStarts(t, marker, 1)
	result, code := restart("intake")
	if code != "" || result != (ScriptRestartReceipt{Phase: "intake", Stopped: true}) {
		t.Fatalf("running script restart: %q %+v", code, result)
	}
	waitStarts(t, marker, 2)

	// A crashing script waits out its backoff; restart starts it at once.
	resourceOK(t, os.WriteFile(filepath.Join(dir, "exit-at-once"), nil, 0600))
	result, code = restart("intake")
	if code != "" || result != (ScriptRestartReceipt{Phase: "intake", Stopped: true}) {
		t.Fatalf("second restart: %q %+v", code, result)
	}
	waitStarts(t, marker, 3)
	time.Sleep(300 * time.Millisecond)
	result, code = restart("intake")
	if code != "" || result != (ScriptRestartReceipt{Phase: "intake", Stopped: false}) {
		t.Fatalf("backoff restart: %q %+v", code, result)
	}
	waitStarts(t, marker, 4)

	view, err := resolveFlow(t.Context(), f.local, cfg, f.owner, "")
	resourceOK(t, err)
	off, err := f.local.ObserveAutopilots(t.Context(), view, "intake", view.Autopilots["intake"].Revision)
	resourceOK(t, err)
	if _, code := restart("intake"); code != codeConflict {
		t.Fatalf("restart with autopilot off returned %q", code)
	}
	_, err = f.local.ObserveAutopilots(t.Context(), off, "intake", off.Autopilots["intake"].Revision)
	resourceOK(t, err)
	_, err = f.local.PauseProjectExecution(f.owner, 1, "operator")
	resourceOK(t, err)
	if _, code := restart("intake"); code != codeConflict {
		t.Fatalf("restart with execution paused returned %q", code)
	}
	cancel()
	<-stopped
	canceled, stop := context.WithCancel(t.Context())
	stop()
	if _, err := s.restartScript(canceled, phaseScopeRequest{ProjectID: f.owner, Phase: "intake", Actor: "operator"}); err == nil {
		t.Fatal("restart without a running supervisor succeeded")
	}
}

func TestWatchersRunRPC(t *testing.T) {
	f := newResourceFixture(t)
	registerFixtureRepository(t, f)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	resourceOK(t, os.WriteFile(filepath.Join(dir, "watch"), []byte("#!/bin/sh\nexit 0\n"), 0600))
	resourceOK(t, os.WriteFile(cfg, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"check","watchers":[{"script":"watch","interval":"1h","statuses":["queued"]}]},{"name":"plain"},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, f.owner)), 0600))
	helper, marker := fakePhaseHelper(t, dir)
	resourceOK(t, os.WriteFile(filepath.Join(dir, "exit-at-once"), nil, 0600))
	host := localScriptHost
	host.executable = func() (string, error) { return helper, nil }
	var pending sync.WaitGroup
	s := phaseRuns{worker: autopilotWorker{Config{ConfigFile: cfg}, &Runner{resources: f.resources}}, ctx: t.Context(), active: &pending,
		watcherRuns: make(chan watcherRunRequest)}
	view, err := resolveFlow(t.Context(), f.local, cfg, f.owner, "")
	resourceOK(t, err)
	queued, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Watched"})
	resourceOK(t, err)
	filtered, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Filtered"})
	resourceOK(t, err)
	_, err = f.local.UpdateCard(view, filtered.ID, filtered.Revision, tracking.CardUpdate{Phase: "check", Status: tracking.StatusWaitingForUser, Actor: "fixture"}, false)
	resourceOK(t, err)
	elsewhere, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Elsewhere"})
	resourceOK(t, err)
	_, err = f.local.UpdateCard(view, elsewhere.ID, elsewhere.Revision, tracking.CardUpdate{Phase: "plain", Status: tracking.StatusQueued, Actor: "fixture"}, false)
	resourceOK(t, err)
	run := func(phase string, task tracking.TaskID) (any, errorCode) {
		return s.dispatch(t.Context(), request{Method: watchersRunMethod,
			Params: triggerParams(t, phaseScopeRequest{ProjectID: f.owner, Phase: phase, TaskID: task, Actor: "operator"})})
	}
	if _, code := s.dispatch(t.Context(), request{Method: watchersRunMethod, Params: jsontext.Value(fmt.Sprintf(`{"project_id":%q,"phase":"check","actor":""}`, f.owner))}); code != codeInvalidInput {
		t.Fatalf("missing actor returned %q", code)
	}
	for _, phase := range []string{"plain", "missing"} {
		if _, code := run(phase, ""); code != codeInvalidInput {
			t.Fatalf("phase %s without watchers returned %q", phase, code)
		}
	}
	if _, code := run("check", elsewhere.ID); code != codeConflict {
		t.Fatalf("card in another phase returned %q", code)
	}
	if _, code := run("check", tracking.TaskID(strings.Repeat("f", 32))); code != codeNotFound {
		t.Fatalf("unknown card returned %q", code)
	}

	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		s.worker.loopWatchers(ctx, host, s.watcherRuns)
	}()
	defer func() { cancel(); <-stopped }()
	if got := waitStarts(t, marker, 1); got[0] != string(queued.ID) {
		t.Fatalf("first watcher ran for %v", got)
	}
	result, code := run("check", "")
	if code != "" || result != (WatcherRunReceipt{Started: 1}) {
		t.Fatalf("phase run now: %q %+v", code, result)
	}
	waitStarts(t, marker, 2)
	result, code = run("check", filtered.ID)
	if code != "" || result != (WatcherRunReceipt{}) {
		t.Fatalf("filtered status ran: %q %+v", code, result)
	}
	// A watcher still running is counted, never doubled.
	resourceOK(t, os.Remove(filepath.Join(dir, "exit-at-once")))
	result, code = run("check", queued.ID)
	if code != "" || result != (WatcherRunReceipt{Started: 1}) {
		t.Fatalf("card run now: %q %+v", code, result)
	}
	waitStarts(t, marker, 3)
	result, code = run("check", queued.ID)
	if code != "" || result != (WatcherRunReceipt{Running: 1}) {
		t.Fatalf("running watcher was doubled: %q %+v", code, result)
	}
	_, err = f.local.PauseProjectExecution(f.owner, 1, "operator")
	resourceOK(t, err)
	if _, code := run("check", ""); code != codeConflict {
		t.Fatalf("paused execution returned %q", code)
	}
	cancel()
	<-stopped
	canceled, stop := context.WithCancel(t.Context())
	stop()
	_, err = f.local.EnableProjectExecution(f.owner, 2, "operator")
	resourceOK(t, err)
	if _, err := s.runWatchers(canceled, phaseScopeRequest{ProjectID: f.owner, Phase: "check", Actor: "operator"}); err == nil {
		t.Fatal("run-now without a running supervisor succeeded")
	}
	waitStarts(t, marker, 3)
}

func TestTriggerMethodsOverSocket(t *testing.T) {
	f := newResourceFixture(t)
	registerFixtureRepository(t, f)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	resourceOK(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("synthetic"), 0600))
	resourceOK(t, os.WriteFile(cfg, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex"}},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, f.owner)), 0600))
	view, err := resolveFlow(t.Context(), f.local, cfg, f.owner, "")
	resourceOK(t, err)
	card, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Card"})
	resourceOK(t, err)
	other, err := f.local.CreateFlowTask(view, tracking.NewTask{Title: "Other"})
	resourceOK(t, err)
	client := serveNativeFixture(t, f, Config{ConfigFile: cfg, nativeCodexPath: filepath.Join(dir, "missing-codex")})
	ctx := t.Context()
	_, err = client.TriggerRun(ctx, f.owner, "intake", card.ID, card.Revision+1, "operator")
	resourceError(t, err, tracking.ErrConflict)
	_, _, err = f.local.TriggerAutopilot(view, "intake", other.ID, other.Revision, "operator")
	resourceOK(t, err)
	_, err = client.TriggerRun(ctx, f.owner, "intake", card.ID, card.Revision, "operator")
	resourceError(t, err, ErrPhaseCapacity)
	_, err = client.RestartPhaseScript(ctx, f.owner, "intake", "operator")
	resourceError(t, err, tracking.ErrInvalid)
	_, err = client.RunWatchersNow(ctx, f.owner, "intake", "", "operator")
	resourceError(t, err, tracking.ErrInvalid)

	for _, grant := range []flowGrant{
		{role: flowAgent, owner: f.owner, task: card.ID, run: tracking.RunID("run_" + strings.Repeat("c", 32))},
		{role: flowScript, owner: f.owner, phase: "intake"},
		{role: flowWatcher, owner: f.owner, phase: "intake", task: card.ID},
	} {
		key, revoke := f.resources.flowCredentials.issue(grant)
		t.Setenv(FlowLeaseEnv, key)
		_, err = client.TriggerRun(ctx, f.owner, "intake", card.ID, card.Revision, "agent")
		resourceError(t, err, ErrFlowCredential)
		_, err = client.RestartPhaseScript(ctx, f.owner, "intake", "agent")
		resourceError(t, err, ErrFlowCredential)
		_, err = client.RunWatchersNow(ctx, f.owner, "intake", card.ID, "agent")
		resourceError(t, err, ErrFlowCredential)
		revoke()
	}
}

func TestTriggerSupervisorExchangeFailures(t *testing.T) {
	requests := make(chan int)
	reply := make(chan int)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := exchange(canceled, requests, 1, reply); err != context.Canceled {
		t.Fatalf("unsent request: %v", err)
	}
	waiting, stop := context.WithCancel(t.Context())
	go func() { <-requests; stop() }()
	if _, err := exchange(waiting, requests, 1, reply); err != context.Canceled {
		t.Fatalf("unanswered request: %v", err)
	}

	f := newResourceFixture(t)
	registerFixtureRepository(t, f)
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config.json")
	resourceOK(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("synthetic"), 0600))
	resourceOK(t, os.WriteFile(filepath.Join(dir, "discover"), []byte("#!/bin/sh\nexit 0\n"), 0600))
	resourceOK(t, os.WriteFile(filepath.Join(dir, "watch"), []byte("#!/bin/sh\nexit 0\n"), 0600))
	resourceOK(t, os.WriteFile(cfg, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"intake","skills":{"inspect":"SKILL.md"},"autopilot":{"skill":"inspect","harness":"codex","script":"discover","default":"on"}},{"name":"check","watchers":[{"script":"watch","interval":"1h"}]},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, f.owner)), 0600))
	s := phaseRuns{worker: autopilotWorker{Config{ConfigFile: cfg}, &Runner{resources: f.resources}}, ctx: t.Context(),
		restarts: make(chan scriptRestartRequest), watcherRuns: make(chan watcherRunRequest)}
	// The supervisor's own refusal reaches the caller.
	go func() {
		req := <-s.restarts
		req.reply <- scriptRestartResult{err: tracking.ErrConflict}
	}()
	if _, err := s.restartScript(t.Context(), phaseScopeRequest{ProjectID: f.owner, Phase: "intake", Actor: "operator"}); err != tracking.ErrConflict {
		t.Fatalf("supervisor refusal: %v", err)
	}
	abandoned, abandon := context.WithCancel(t.Context())
	go func() { <-s.watcherRuns; abandon() }()
	if _, err := s.runWatchers(abandoned, phaseScopeRequest{ProjectID: f.owner, Phase: "check", Actor: "operator"}); err != context.Canceled {
		t.Fatalf("abandoned watcher run: %v", err)
	}
	// A watchers-only flow reads execution control only for the run itself.
	resourceOK(t, os.WriteFile(cfg, []byte(fmt.Sprintf(`{"version":1,"flows":{"fixture":{"phases":[{"name":"check","watchers":[{"script":"watch","interval":"1h"}]},{"name":"done"}],"done":"done"}},"projects":{%q:{"flow":"fixture"}}}`, f.owner)), 0600))
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "project.execution", Key: string(f.owner), Value: []byte("broken")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	if _, err := s.runWatchers(t.Context(), phaseScopeRequest{ProjectID: f.owner, Phase: "check", Actor: "operator"}); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("unreadable execution control ran watchers: %v", err)
	}
}
