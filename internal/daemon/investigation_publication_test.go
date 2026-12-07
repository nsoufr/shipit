package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/harness"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func completedInvestigation(t *testing.T) (*resourceFixture, investigator, tracking.Run, tracking.InvestigationSpec, tracking.HarnessExecution, string) {
	t.Helper()
	f := newResourceFixture(t)
	run, spec := bindInvestigationFixture(t, f, config.Codex)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	owned, err := f.resources.Acquire(t.Context(), f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	sh := codexFixture(t, "printf '%s' "+codexShellLiteral(investigationCodexOutput(investigationReport(f.commit)))+"\n")
	inv, err := sh.Invocation(harness.CodexRequest{Model: spec.Route.Model, Prompt: "fixture", Timeout: time.Second})
	resourceOK(t, err)
	execution, err := runner.Execute(t.Context(), f.owner, run.ID, run.Revision, inv, nil)
	resourceOK(t, err)
	run, err = f.local.GetRun(f.owner, run.ID)
	resourceOK(t, err)
	return f, investigator{runner: runner}, run, spec, execution, owned.Worktree
}

func TestInvestigationOldPublicationPreservesNewerLaunch(t *testing.T) {
	f, w, old, spec, execution, _ := completedInvestigation(t)
	task, err := f.local.GetTask(f.owner, old.TaskID)
	resourceOK(t, err)
	task, err = f.local.TransitionTask(f.owner, task.ID, task.Revision, tracking.AwaitShapingDecision, task.PR)
	resourceOK(t, err)
	plan, err := w.runner.artifacts.CreateArtifact(f.owner, task.ID, tracking.ArtifactDraft{Title: "Operator plan"}, strings.NewReader("operator-authored plan"))
	resourceOK(t, err)
	input := tracking.DecisionInput{Action: tracking.Release, Actor: "operator", Plan: tracking.PlanVersion{ArtifactID: plan.ID, Version: plan.Version}}
	task, _, err = f.local.RecordHumanDecision(f.owner, task.ID, task.Revision, input)
	resourceOK(t, err)
	input.Action = tracking.ReturnToShaping
	task, _, err = f.local.RecordHumanDecision(f.owner, task.ID, task.Revision, input)
	resourceOK(t, err)
	claim, err := f.local.Reservations(f.settings).Reserve(f.owner, task.ID, task.Revision)
	resourceOK(t, err)
	newer, err := f.local.BindInvestigation(claim, spec)
	resourceOK(t, err)
	_, err = f.resources.Acquire(t.Context(), f.owner, newer.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	bundle, err := f.local.GetRunResources(f.owner, newer.ID)
	resourceOK(t, err)
	_, launch, err := f.local.RecordHarnessLaunch(f.owner, newer.ID, newer.Revision, bundle.Revision, "codex", nil)
	resourceOK(t, err)
	running, err := f.local.GetTask(f.owner, task.ID)
	resourceOK(t, err)
	_, err = f.local.FinishHarnessExecution(launch, tracking.HarnessCompletion{Outcome: tracking.HarnessStartFailed})
	resourceOK(t, err)
	resourceOK(t, w.publish(t.Context(), old, spec, execution))
	current, err := f.local.GetTask(f.owner, task.ID)
	resourceOK(t, err)
	entry, err := f.local.GetInboxEntry(f.owner, tracking.InboxID(old.ClaimID))
	resourceOK(t, err)
	if current.Revision != running.Revision || current.Status != tracking.StatusRunning ||
		current.InvestigationFailure != "" || entry.Kind != tracking.InboxDecision ||
		entry.Provenance.Reference != string(old.ID) {
		t.Fatalf("older evidence changed the newer run's task: before=%+v after=%+v inbox=%+v", running, current, entry)
	}
	resourceOK(t, f.local.FinishInvestigation(f.owner, newer.ID, investigationFailure("newer run failed")))
	current, err = f.local.GetTask(f.owner, task.ID)
	resourceOK(t, err)
	if current.Status != tracking.StatusFailed || current.InvestigationFailure != newer.ID {
		t.Fatalf("newer run could not publish its own failure: %+v", current)
	}
}

func TestInvestigationReplayedSummaryChecksStoredBytes(t *testing.T) {
	for _, damage := range []string{"missing", "wrong bytes"} {
		t.Run(damage, func(t *testing.T) {
			f, w, run, spec, execution, workspace := completedInvestigation(t)
			body, err := w.readInvestigationEvidence(t.Context(), run, spec, workspace, *execution.Completion)
			resourceOK(t, err)
			version, err := w.runner.artifacts.WriteInvestigationEvidence(run, body)
			resourceOK(t, err)
			paths, err := filepath.Glob(filepath.Join(f.data, "artifacts", fmt.Sprintf("%s.%s.%s.*", f.owner, run.TaskID, version.ID)))
			resourceOK(t, err)
			if len(paths) != 1 {
				t.Fatalf("expected one pinned blob, got %v", paths)
			}
			if damage == "missing" {
				resourceOK(t, os.Remove(paths[0]))
			} else {
				resourceOK(t, os.WriteFile(paths[0], []byte(strings.Repeat("?", len(body))), 0600))
			}
			f.reopen(t)
			resourceOK(t, f.local.RecoverInterruptedExecutions(t.Context()))
			w.runner, err = NewRunner(f.resources)
			resourceOK(t, err)
			resourceOK(t, w.reconcile(t.Context()))
			entry, err := f.local.GetInboxEntry(f.owner, tracking.InboxID(run.ClaimID))
			resourceOK(t, err)
			task, err := f.local.GetTask(f.owner, run.TaskID)
			resourceOK(t, err)
			wantOutput := investigationOutputRefs(*execution.Completion)
			if entry.Kind != tracking.InboxDecision || task.Status != tracking.StatusFailed || task.InvestigationFailure != run.ID ||
				len(wantOutput) == 0 || len(entry.Artifacts) != len(wantOutput) || entry.Artifacts[0] != wantOutput[0] {
				t.Fatalf("damaged summary was not exposed as an evidence failure: %+v %+v", task, entry)
			}
		})
	}
}

func TestInvestigationPublicationRejectsMissingAndDamagedReportRecords(t *testing.T) {
	f, w, run, spec, execution, workspace := completedInvestigation(t)
	result := tracking.InvestigationResult{
		Outcome: tracking.InvestigationHandoff, Message: "Evidence is ready", Action: "Review evidence",
		Evidence: []tracking.InboxArtifactRef{{ID: tracking.ArtifactID(run.ClaimID), Version: 1}},
	}
	resourceError(t, f.local.FinishInvestigation(f.owner, run.ID, result), store.ErrCorrupt)
	body, err := w.readInvestigationEvidence(t.Context(), run, spec, workspace, *execution.Completion)
	resourceOK(t, err)
	_, err = w.runner.artifacts.WriteInvestigationEvidence(run, body)
	resourceOK(t, err)
	resourceOK(t, f.db.Write([]store.Change{{Namespace: "tracking.artifacts." + string(f.owner) + "." + string(run.TaskID),
		Key: string(run.ClaimID), Value: []byte("invalid version")}},
		[]store.NewEvent{{Namespace: "fixture", Data: []byte("corrupt investigation summary head")}}))
	_, err = w.runner.artifacts.WriteInvestigationEvidence(run, body)
	resourceError(t, err, store.ErrCorrupt)
}

func TestInvestigationStartupAndNativeRequirePublication(t *testing.T) {
	for _, scenario := range []string{"missing purpose", "outcome only", "historical handoff", "missing handoff entry",
		"damaged completion", "missing continuation", "missing summary head", "missing summary version"} {
		t.Run(scenario, func(t *testing.T) {
			f, w, run, spec, execution, _ := completedInvestigation(t)
			erase := func(namespace, key string) {
				t.Helper()
				resourceOK(t, f.db.Write([]store.Change{{Namespace: namespace, Key: key, Delete: true}},
					[]store.NewEvent{{Namespace: "fixture", Data: []byte(scenario)}}))
			}
			switch scenario {
			case "missing purpose":
				erase("execution.investigations", string(run.ID))
			case "outcome only":
				raw, err := json.Marshal(tracking.Investigation{ProjectID: f.owner, RunID: run.ID, InvestigationSpec: spec, Outcome: tracking.InvestigationHandoff})
				resourceOK(t, err)
				resourceOK(t, f.db.Write([]store.Change{{Namespace: "execution.investigations", Key: string(run.ID), Value: raw}},
					[]store.NewEvent{{Namespace: "fixture", Data: []byte("forge stopped attempt outcome")}}))
			default:
				resourceOK(t, w.publish(t.Context(), run, spec, execution))
				artifactHead := "tracking.artifacts." + string(f.owner) + "." + string(run.TaskID)
				harnessRow := "execution.harness." + string(f.owner)
				switch scenario {
				case "missing handoff entry":
					erase("inbox.entries."+string(f.owner), string(run.ClaimID))
				case "damaged completion":
					erase(harnessRow, string(run.ID))
				case "missing continuation":
					execution.Completion.Result.Continuation = harness.Continuation{}
					raw, err := json.Marshal(execution)
					resourceOK(t, err)
					resourceOK(t, f.db.Write([]store.Change{{Namespace: harnessRow, Key: string(run.ID), Value: raw}},
						[]store.NewEvent{{Namespace: "fixture", Data: []byte(scenario)}}))
				case "missing summary head":
					erase(artifactHead, string(run.ClaimID))
				case "missing summary version":
					erase("tracking.artifact_versions."+string(f.owner)+"."+string(run.TaskID)+"."+string(run.ClaimID), "0000000000000001")
				}
				if scenario != "historical handoff" {
					break
				}
				resourceOK(t, w.publish(t.Context(), run, spec, execution))
				entry, err := f.local.GetInboxEntry(f.owner, tracking.InboxID(run.ClaimID))
				resourceOK(t, err)
				_, err = f.local.ResolveInboxEntry(f.owner, entry.ID, entry.Revision, tracking.InboxResolutionInput{Actor: "operator", Disposition: tracking.InboxAcknowledged})
				resourceOK(t, err)
				plan, err := w.runner.artifacts.CreateArtifact(f.owner, run.TaskID, tracking.ArtifactDraft{Title: "Operator plan"}, strings.NewReader("operator-authored plan"))
				resourceOK(t, err)
				task, err := f.local.GetTask(f.owner, run.TaskID)
				resourceOK(t, err)
				_, _, err = f.local.RecordHumanDecision(f.owner, task.ID, task.Revision, tracking.DecisionInput{Action: tracking.Release, Actor: "operator",
					Plan: tracking.PlanVersion{ArtifactID: plan.ID, Version: plan.Version}})
				resourceOK(t, err)
			}
			f.reopen(t)
			startupErr := f.local.RecoverInterruptedExecutions(t.Context())
			if startupErr == nil {
				var err error
				w.runner, err = NewRunner(f.resources)
				resourceOK(t, err)
				startupErr = w.reconcile(t.Context())
			}
			target, _, selectionErr := f.local.FindNativeTarget(f.owner, run.TaskID, run.ID)
			if scenario == "historical handoff" {
				resourceOK(t, startupErr)
				resourceOK(t, selectionErr)
				if target.RunID != run.ID || target.SessionID != codexFixtureThread {
					t.Fatalf("historical handoff changed identity: %+v", target)
				}
			} else {
				resourceError(t, startupErr, store.ErrCorrupt)
				if selectionErr == nil {
					t.Fatalf("selected an unpublished or damaged handoff: %+v", target)
				}
			}
		})
	}
}

func TestInvestigationDamagedPrerequisiteBlocksAdmission(t *testing.T) {
	for _, reason := range []string{"route", "repository", "provider"} {
		t.Run(reason, func(t *testing.T) {
			f := newResourceFixture(t)
			identity, err := project.Discover(t.Context(), f.repo)
			resourceOK(t, err)
			_, err = f.local.EnsureProjectRepository(identity)
			resourceOK(t, err)
			runner, err := NewRunner(f.resources)
			resourceOK(t, err)
			w := investigator{cfg: Config{nativeCodexPath: nativeFixturePath(t, investigationCodexProbe)}, runner: runner}
			task, err := f.local.CreateTask(f.owner, tracking.NewTask{Title: "Eligible report"})
			resourceOK(t, err)
			resourceOK(t, f.db.Write([]store.Change{{Namespace: "execution.investigation_prerequisites", Key: string(f.owner) + "/" + reason, Value: []byte("{}")}},
				[]store.NewEvent{{Namespace: "fixture", Data: []byte("missing prerequisite inbox reference")}}))
			_, err = w.prepare(t.Context(), task, config.Route{Harness: config.Codex})
			resourceError(t, err, store.ErrCorrupt)
		})
	}
}

func TestInvestigationStartupRejectsOrphanPurposeRows(t *testing.T) {
	f := newResourceFixture(t)
	run, _ := bindInvestigationFixture(t, f, config.Codex)
	runner, err := NewRunner(f.resources)
	resourceOK(t, err)
	w := investigator{runner: runner}
	damage := func(change store.Change) {
		t.Helper()
		resourceOK(t, f.db.Write([]store.Change{change},
			[]store.NewEvent{{Namespace: "fixture", Data: []byte("orphan investigation purpose")}}))
	}
	damage(store.Change{Namespace: "execution.runs." + string(f.owner), Key: string(run.ID), Delete: true})
	resourceError(t, w.reconcile(t.Context()), tracking.ErrNotFound)
	damage(store.Change{Namespace: "execution.investigations", Key: string(run.ID), Value: []byte("{}")})
	resourceError(t, w.reconcile(t.Context()), store.ErrCorrupt)
}

func TestInvestigationCanceledStartupOnEmptyStore(t *testing.T) {
	db, err := store.Open(filepath.Join(t.TempDir(), "empty.db"))
	resourceOK(t, err)
	defer db.Close()
	runner, err := NewRunner(&Resources{local: tracking.NewLocal(db, nil), dataDir: t.TempDir()})
	resourceOK(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	resourceError(t, (investigator{runner: runner}).reconcile(ctx), context.Canceled)
}

func TestInvestigationRouteNoticeRequiresRecoveryAndPreservesHistory(t *testing.T) {
	f := newResourceFixture(t)
	identity, err := project.Discover(t.Context(), f.repo)
	resourceOK(t, err)
	_, err = f.local.EnsureProjectRepository(identity)
	resourceOK(t, err)
	root := t.TempDir()
	cfg := filepath.Join(root, "config.json")
	w := investigator{cfg: Config{ConfigFile: cfg, nativeCodexPath: nativeFixturePath(t, investigationCodexProbe+
		"\n/bin/cat >/dev/null\nprintf '%s' "+codexShellLiteral(investigationCodexOutput(investigationReport(f.commit)))+"\n")}}
	_, err = f.local.CreateTask(f.owner, tracking.NewTask{Title: "First"})
	resourceOK(t, err)
	restart := func() {
		t.Helper()
		f.reopen(t)
		var err error
		w.runner, err = NewRunner(f.resources)
		resourceOK(t, err)
		resourceOK(t, w.reconcile(t.Context()))
	}
	restart()
	var wg sync.WaitGroup
	const missing = `{"version":1}`
	schedule := func(document string) {
		t.Helper()
		resourceOK(t, os.WriteFile(cfg, []byte(document), 0600))
		resourceOK(t, w.schedule(t.Context(), &wg))
		wg.Wait()
	}
	notices := func(unresolved bool) []tracking.InboxEntry {
		t.Helper()
		page, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{Unresolved: unresolved}, tracking.PageRequest{})
		resourceOK(t, err)
		var result []tracking.InboxEntry
		for _, e := range page.Items {
			if e.Kind == tracking.InboxIntegrationFailure && e.Provenance.Reference == "route" {
				result = append(result, e)
			}
		}
		return result
	}
	schedule(missing)
	first := notices(true)
	if len(first) != 1 {
		t.Fatalf("first outage notices: %+v", first)
	}
	_, err = f.local.ResolveInboxEntry(f.owner, first[0].ID, first[0].Revision, tracking.InboxResolutionInput{Actor: "operator", Disposition: tracking.InboxAcknowledged})
	resourceOK(t, err)
	restart()
	schedule(missing)
	if during := notices(true); len(during) != 0 {
		t.Fatalf("resolving an ongoing outage generated duplicates: %+v", during)
	}
	schedule(`{"version":1,"roles":{"investigate":{"harness":"codex"}}}`)
	restart()
	_, err = f.local.CreateTask(f.owner, tracking.NewTask{Title: "Second"})
	resourceOK(t, err)
	schedule(missing)
	schedule(missing)
	current, history := notices(true), notices(false)
	if len(current) != 1 || len(history) != 2 || current[0].ID == first[0].ID {
		t.Fatalf("recurring outage notices: current=%+v history=%+v", current, history)
	}
	previous, err := f.local.GetInboxEntry(f.owner, first[0].ID)
	resourceOK(t, err)
	if previous.Resolution == nil || previous.Resolution.Actor != "operator" {
		t.Fatalf("previous resolution changed: %+v", previous)
	}
}
