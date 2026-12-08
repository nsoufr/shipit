package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
	"golang.org/x/sys/unix"
)

func TestAcceptedProbeObservesTrackedMerge(t *testing.T) {
	f := newQADaemonFixture(t)
	f.publication.observePull = func(out http.ResponseWriter, _ *http.Request) bool {
		fmt.Fprintf(out, `{"id":42,"number":1,"state":"closed","merged":true,"merge_commit_sha":%q,
			"merged_at":"2026-08-07T06:05:04Z","updated_at":"2026-08-07T06:05:05Z",
			"head":{"ref":"contributor","sha":%q,"repo":null},
			"base":{"ref":"main","sha":%q,"repo":{"id":24,"full_name":"fixture/qa"}}}`, f.commit, f.head, f.commit)
		return true
	}
	settings, err := os.ReadFile(f.cfg.ConfigFile)
	check(t, err)
	settingsWithProbe := strings.Replace(string(settings), `"roles":{`, `"roles":{"deployment-probe":{"harness":"codex","model":"fixture"},`, 1)
	check(t, os.WriteFile(f.cfg.ConfigFile, []byte(settingsWithProbe), 0600))
	inputPath := filepath.Join(t.TempDir(), "probe-input")
	answer := probeInput(f.commit)
	answer.GapRequirements = []tracking.ProbeGapRequirement{{Index: 1, Gap: answer.Gaps[0], Kind: tracking.ProbeGapRuntimeUntested}}
	result := fmt.Sprintf(`{"state":"deployed","deployment_id":"fixture-rollout","deployed_revision":%q,"evidence":["observed production rollout"]}`, f.commit)
	answer.Script = "#!/bin/sh\n/bin/cat > " + codexShellLiteral(inputPath) + "\nprintf '%s\\n' " + codexShellLiteral(result) + "\n"
	f.cfg.nativeCodexPath = probeFixtureExecutable(t, "printf '%s' "+codexShellLiteral(probeFixtureResponse(t, answer))+"\n")
	cancel, done := start(t, f.cfg)
	defer func() {
		cancel()
		stopped(t, done)
	}()
	client := Client{RuntimeDir: f.cfg.RuntimeDir}
	run, err := client.Probe(t.Context(), "investigate", f.owner, "", "")
	check(t, err)
	deadline := time.Now().Add(5 * time.Second)
	for run.State != tracking.ProbeReady {
		if time.Now().After(deadline) || run.State == tracking.ProbeFailed {
			t.Fatalf("synthetic proposal never became reviewable: %+v", run)
		}
		time.Sleep(10 * time.Millisecond)
		run, err = client.Probe(t.Context(), "show", f.owner, run.ID, "")
		check(t, err)
	}
	_, err = os.Stat(inputPath)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("candidate executed before acceptance: %v", err)
	}
	accepted, err := client.Probe(t.Context(), "accept", f.owner, run.ID, run.Token)
	check(t, err)
	if accepted.Accepted == nil {
		t.Fatal("fixture did not accept exact candidate")
	}
	deadline = time.Now().Add(5 * time.Second)
	var observed tracking.DeliveryOutcome
	var received bool
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(inputPath)
		if err == nil && strings.Contains(string(raw), f.commit) {
			received = true
			task, err := client.GetTask(t.Context(), f.owner, f.task.ID)
			check(t, err)
			observed = task.Delivery
			if task.Delivery.State == tracking.DeliveryDeployed && task.Delivery.DeploymentID == "fixture-rollout" {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !received {
		t.Fatalf("accepted deployment probe never received actual merged revision %s", f.commit)
	}
	t.Fatalf("accepted deployment probe received actual merged revision %s, delivery outcome %+v", f.commit, observed)
}

func deliveryProcessFixture(t *testing.T, script string) (deliveryWorker, tracking.DeliveryLaunch) {
	t.Helper()
	f := newQADaemonFixture(t)
	qa := f.worker(t)
	local := qa.runner.resources.local
	settings, err := config.Load(f.cfg.ConfigFile)
	check(t, err)
	settingsLedger := local.Reservations(settings)
	run, made, err := settingsLedger.BeginProbe(f.owner, config.Route{Harness: config.Codex, Model: "test"}, f.commit)
	check(t, err)
	if !made {
		t.Fatal("fixture did not admit setup")
	}
	candidate := tracking.ProbeCandidate{Script: script, Services: []string{"app"}, Environments: []string{"prod"},
		Sources: []tracking.ProbeSource{{Path: "payload", Blob: f.commit}}, Observations: []string{"test fixture"}, Gaps: []string{"synthetic"},
		GapRequirements: []tracking.ProbeGapRequirement{{Index: 1, Gap: "synthetic", Kind: tracking.ProbeGapRuntimeUntested}},
		Syntax:          "passed", Protocol: tracking.ProbeProtocol}
	_, err = local.UpdateProbe(f.owner, run.ID, tracking.ProbePrepared, tracking.ProbeLaunching, "", nil, "")
	check(t, err)
	_, err = local.UpdateProbe(f.owner, run.ID, tracking.ProbeLaunching, tracking.ProbeReady, "", &candidate, "child-reaped-group-absent")
	check(t, err)
	view, err := local.ShowProbe(f.owner, run.ID)
	check(t, err)
	_, err = local.AcceptProbe(f.owner, run.ID, view.Token)
	check(t, err)
	binding, _ := settings.BuildBinding(f.owner)
	pull := scm.PullRequest{Repository: binding.Repository, Number: 1}
	check(t, local.RecordPRObservation(t.Context(), f.task, tracking.PRObservation{}, tracking.PRObservation{
		State: tracking.PRMerged, Pull: pull, PullID: 42, Head: f.head, Base: f.commit, Merge: tracking.PRMergeReceipt{Revision: f.commit}}, nil))
	launch, err := settingsLedger.BeginDelivery(f.owner, f.task.ID, pull)
	check(t, err)
	if launch.Attempt.ID == "" || launch.Script != script {
		t.Fatalf("fixture lost accepted bytes: %+v", launch)
	}
	return deliveryWorker{cfg: f.cfg, local: local}, launch
}

func TestDeploymentProbeProcessReceipts(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"zero exit", `printf '%s\n' '{"state":"pending"}'`, ""},
		{"credentials failed", `printf '%s\n' '{"state":"deployed"}'; exit 7`, "nonzero-exit"},
		{"malformed", `printf '%s\n' 'invalid'`, "invalid-output"},
		{"oversized", `/bin/dd if=/dev/zero bs=1048576 count=2 2>/dev/null`, "invalid-output"},
		{"timeout", `exec /bin/sleep 10`, "timeout"},
		{"known credential", `printf '{"state":"unknown","evidence":["%s"]}\n' "$SHIPIT_DELIVERY_FIXTURE_TOKEN"`, "sensitive-output"},
		{"spawn failure", `exit 0`, "spawn-failed"},
		{"scratch unavailable", `exit 0`, "scratch-unavailable"},
		{"write unavailable", `exit 0`, "scratch-unavailable"},
		{"pipes unavailable", `exit 0`, "capture-unavailable"},
		{"canceled prepared", `exit 0`, "canceled-before-launch"},
		{"new authority", `exit 0`, "authority-changed"},
		{"live authority change", `exec /bin/sleep 10`, "authority-changed"},
		{"group still live", `/bin/sleep 2 >/dev/null 2>&1 & printf '%s\n' '{"state":"pending"}'`, "process-stop-unconfirmed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worker, launch := deliveryProcessFixture(t, "#!/bin/sh\n"+tc.body+"\n")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			timeout := time.Second
			owner := launch.Attempt.Subject.Owner
			switch tc.name {
			case "timeout":
				timeout = 30 * time.Millisecond
			case "known credential":
				t.Setenv("SHIPIT_DELIVERY_FIXTURE_TOKEN", "synthetic-secret-only")
				t.Setenv("SHIPIT_BUILD_TOKEN_QA", "")
			case "spawn failure":
				t.Setenv("SHIPIT_DELIVERY_BIG", strings.Repeat("x", 2<<20))
			case "scratch unavailable":
				worker.cfg.DataDir = filepath.Join(t.TempDir(), "missing")
			case "write unavailable":
				deliveryExhaustDescriptors(t, 0)
			case "pipes unavailable":
				deliveryExhaustDescriptors(t, 1)
			case "canceled prepared":
				cancel()
			case "new authority":
				control, err := worker.local.GetProjectExecution(owner)
				check(t, err)
				_, err = worker.local.PauseProjectExecution(owner, control.Revision, "fixture")
				check(t, err)
			case "live authority change":
				control, err := worker.local.GetProjectExecution(owner)
				check(t, err)
				changed := make(chan error, 1)
				go func() {
					time.Sleep(200 * time.Millisecond)
					_, err := worker.local.PauseProjectExecution(owner, control.Revision, "fixture")
					changed <- err
				}()
				defer func() { check(t, <-changed) }()
			}
			stopped, reason, result := worker.probe(ctx, launch, "SHIPIT_BUILD_TOKEN_QA", timeout)
			if reason != tc.want || stopped != (tc.name != "group still live") || (result != nil) != (tc.want == "") {
				t.Fatalf("want %q, got stopped=%t reason=%s result=%+v", tc.want, stopped, reason, result)
			}
			if tc.name != "write unavailable" && tc.name != "pipes unavailable" {
				check(t, worker.local.FinishDelivery(launch.Attempt, stopped, reason, result))
			}
		})
	}
}

func deliveryExhaustDescriptors(t *testing.T, leave int) {
	t.Helper()
	var old unix.Rlimit
	check(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &old))
	limit := old
	limit.Cur = min(limit.Cur, 64)
	check(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &limit))
	var held []*os.File
	t.Cleanup(func() {
		for _, file := range held {
			check(t, file.Close())
		}
		check(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &old))
	})
	for {
		file, err := os.Open(os.DevNull)
		if err != nil {
			if !errors.Is(err, unix.EMFILE) {
				t.Fatal(err)
			}
			break
		}
		held = append(held, file)
	}
	for _, file := range held[len(held)-leave:] {
		check(t, file.Close())
	}
	held = held[:len(held)-leave]
}

func TestDeploymentSchedulerSkipsUnreadyAndReportsStorageFaults(t *testing.T) {
	for _, scenario := range []string{
		"configuration", "projects", "project page", "project control", "tasks", "task page",
		"capacity", "invalid probe", "scan canceled", "project scan canceled",
	} {
		t.Run(scenario, func(t *testing.T) {
			f := newQADaemonFixture(t)
			qa := f.worker(t)
			w := deliveryWorker{cfg: f.cfg, local: qa.runner.resources.local}
			var attempts sync.WaitGroup
			defer attempts.Wait()
			settings, err := config.Load(w.cfg.ConfigFile)
			check(t, err)
			binding, _ := settings.BuildBinding(f.owner)
			ctx := t.Context()
			wantErr := false
			switch scenario {
			case "configuration":
				check(t, os.WriteFile(w.cfg.ConfigFile, []byte("bad configuration"), 0600))
			case "projects":
				check(t, qa.db.Close())
				wantErr = true
			case "project page":
				for i := range tracking.DefaultPageSize + 3 {
					_, err := w.local.CreateProject(project.ID(fmt.Sprintf("%064x", i)), tracking.ProjectDraft{Name: "Unbound fixture"})
					check(t, err)
				}
			case "project control":
				qaDamage(t, qa, "project.execution", string(f.owner), []byte("bad"))
				wantErr = true
			case "tasks":
				qaDamage(t, qa, "tracking.tasks."+string(f.owner), string(f.task.ID), []byte("bad"))
				wantErr = true
			case "task page":
				for range tracking.DefaultPageSize + 3 {
					_, err := w.local.CreateTask(f.owner, tracking.NewTask{Title: "Unlinked fixture"})
					check(t, err)
				}
			case "capacity", "invalid probe":
				pull := scm.PullRequest{Repository: binding.Repository, Number: 1}
				check(t, w.local.RecordPRObservation(t.Context(), f.task, tracking.PRObservation{}, tracking.PRObservation{
					State: tracking.PRMerged, Pull: pull, PullID: 42, Head: f.head, Base: f.commit, Merge: tracking.PRMergeReceipt{Revision: f.commit},
				}, nil))
				if scenario == "invalid probe" {
					qaDamage(t, qa, "deployment.probe.heads", string(f.owner), []byte("bad"))
					wantErr = true
					break
				}
				ledger := w.local.Reservations(settings)
				run, _, err := ledger.BeginProbe(f.owner, config.Route{Harness: config.Codex, Model: "fixture"}, f.commit)
				check(t, err)
				_, err = w.local.UpdateProbe(f.owner, run.ID, tracking.ProbePrepared, tracking.ProbeLaunching, "", nil, "")
				check(t, err)
				candidate := &tracking.ProbeCandidate{Script: "#!/bin/sh\nexit 0\n", Services: []string{"app"}, Environments: []string{"prod"},
					Sources: []tracking.ProbeSource{{Path: "payload", Blob: f.commit}}, Observations: []string{"fixture"}, Gaps: []string{"synthetic"},
					GapRequirements: []tracking.ProbeGapRequirement{{Index: 1, Gap: "synthetic", Kind: tracking.ProbeGapRuntimeUntested}},
					Syntax:          "passed", Protocol: tracking.ProbeProtocol}
				_, err = w.local.UpdateProbe(f.owner, run.ID, tracking.ProbeLaunching, tracking.ProbeReady, "", candidate, "child-reaped-group-absent")
				check(t, err)
				view, err := w.local.ShowProbe(f.owner, run.ID)
				check(t, err)
				_, err = w.local.AcceptProbe(f.owner, run.ID, view.Token)
				check(t, err)
				_, err = ledger.Reserve(f.owner, f.task.ID, f.task.Revision)
				check(t, err)
			case "scan canceled", "project scan canceled":
				canceled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = canceled
				wantErr = true
			}
			if scenario == "project scan canceled" {
				err = w.scanProject(ctx, &attempts, settings, f.owner, binding)
			} else {
				err = w.scan(ctx, &attempts)
			}
			if (err != nil) != wantErr {
				t.Fatalf("want scheduling error=%t, got %v", wantErr, err)
			}
			if scenario == "projects" {
				ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
				defer cancel()
				w.loop(ctx)
			}
		})
	}
}

func TestDeploymentProcessJournalFailures(t *testing.T) {
	t.Run("claim already released", func(t *testing.T) {
		w, run := deliveryProcessFixture(t, "#!/bin/sh\nprintf '%s\n' '{\"state\":\"pending\"}'\n")
		w.execute(t.Context(), run, "SHIPIT_BUILD_TOKEN_QA")
		w.execute(t.Context(), run, "SHIPIT_BUILD_TOKEN_QA")
	})
	t.Run("launch journal unavailable", func(t *testing.T) {
		w, run := deliveryProcessFixture(t, "#!/bin/sh\nexit 0\n")
		run.Attempt.Subject.Owner = project.ID("")
		stopped, reason, _ := w.probe(t.Context(), run, "SHIPIT_BUILD_TOKEN_QA", time.Second)
		if !stopped || reason != "launch-journal-unavailable" {
			t.Fatalf("invalid launch journal was not classified: %v %s", stopped, reason)
		}
	})
}

func TestDeploymentStartupReportsCorruptOwnership(t *testing.T) {
	cfg := layout(t)
	check(t, os.Mkdir(cfg.DataDir, 0700))
	db, err := store.Open(filepath.Join(cfg.DataDir, dbName))
	check(t, err)
	check(t, db.Write([]store.Change{{Namespace: "deployment.active", Key: strings.Repeat("a", 64), Value: []byte("unknown-run")}},
		[]store.NewEvent{{Namespace: "fixture.delivery"}}))
	check(t, db.Close())
	cfg.OnReady = func(context.Context) error {
		t.Error("daemon marked corrupt delivery ownership ready")
		return nil
	}
	err = Run(t.Context(), cfg)
	if err == nil || !strings.Contains(err.Error(), "reconcile deployment observation") {
		t.Fatalf("invalid recovery state was not surfaced: %v", err)
	}
}

func TestDeploymentPollingGivesUnobservedPeersATurn(t *testing.T) {
	f := newQADaemonFixture(t)
	qa := f.worker(t)
	at := time.Now().UTC().Add(time.Hour)
	local := tracking.NewLocal(qa.db, func() time.Time { return at })
	w := deliveryWorker{cfg: f.cfg, local: local}
	settings, err := config.Load(f.cfg.ConfigFile)
	check(t, err)
	binding, ok := settings.BuildBinding(f.owner)
	if !ok {
		t.Fatal("fixture missing source control binding")
	}
	tasks := []tracking.Task{f.task}
	for i := 2; i <= 31; i++ {
		task, err := local.CreateExternalReview(f.owner, tracking.NewTask{Title: "Pending deployment"},
			tracking.PRRevision{Identity: fmt.Sprintf("fixture/qa#%d", i), Revision: f.head})
		check(t, err)
		tasks = append(tasks, task)
	}
	for i, task := range tasks {
		pull := scm.PullRequest{Repository: binding.Repository, Number: i + 1}
		check(t, local.RecordPRObservation(t.Context(), task, tracking.PRObservation{}, tracking.PRObservation{
			State: tracking.PRMerged, Pull: pull, PullID: int64(42 + i), Head: f.head, Base: f.commit, Merge: tracking.PRMergeReceipt{Revision: f.commit},
		}, nil))
	}
	run, created, err := local.Reservations(settings).BeginProbe(f.owner, config.Route{Harness: config.Codex, Model: "fixture"}, f.commit)
	check(t, err)
	if !created {
		t.Fatal("fixture could not start setup")
	}
	candidate := &tracking.ProbeCandidate{Script: "#!/bin/sh\nprintf '%s\\n' '{\"state\":\"pending\"}'\n",
		Services: []string{"app"}, Environments: []string{"prod"}, Sources: []tracking.ProbeSource{{Path: "payload", Blob: f.commit}},
		Observations: []string{"fixture scope"}, Gaps: []string{"synthetic"},
		GapRequirements: []tracking.ProbeGapRequirement{{Index: 1, Gap: "synthetic", Kind: tracking.ProbeGapRuntimeUntested}}, Syntax: "passed", Protocol: tracking.ProbeProtocol}
	_, err = local.UpdateProbe(f.owner, run.ID, tracking.ProbePrepared, tracking.ProbeLaunching, "", nil, "")
	check(t, err)
	_, err = local.UpdateProbe(f.owner, run.ID, tracking.ProbeLaunching, tracking.ProbeReady, "", candidate, "child-reaped-group-absent")
	check(t, err)
	review, err := local.ShowProbe(f.owner, run.ID)
	check(t, err)
	_, err = local.AcceptProbe(f.owner, run.ID, review.Token)
	check(t, err)

	// A quick probe can finish within one poll tick. At tick 30 the first
	// pending task is eligible to retry, and the 31st task has never run.
	var attempts sync.WaitGroup
	for range len(tasks) {
		check(t, w.scan(t.Context(), &attempts))
		attempts.Wait()
		at = at.Add(time.Second)
	}
	var unseen []tracking.TaskID
	for _, task := range tasks {
		current, err := local.GetTask(f.owner, task.ID)
		check(t, err)
		if current.Delivery.State != tracking.DeliveryPending || current.Delivery.Attempt == "" {
			unseen = append(unseen, task.ID)
		}
	}
	if len(unseen) != 0 {
		t.Fatalf("pending retries starved %d first observations after %d ticks: %v", len(unseen), len(tasks), unseen)
	}
}
