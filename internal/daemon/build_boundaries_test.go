package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/publication"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func (f daemonBuildFixture) stoppedBuildReport(t *testing.T) (tracking.Run, buildReport, tracking.HarnessExecution) {
	t.Helper()
	ctx := t.Context()
	run := f.bind(t)
	bundle, err := f.resources.Acquire(ctx, f.owner, run.ID, f.repo, f.commit, nil)
	resourceOK(t, err)
	f.worker.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+
		"printf 'updated payload\\n' > payload\nprintf '%s' "+codexShellLiteral(investigationCodexOutput(daemonBuildReport(f.commit)))+"\n")
	invocation, err := f.worker.buildInvocation(ctx, f.spec.Route, "Reviewed plan", testBuildToken)
	resourceOK(t, err)
	execution, err := f.worker.runner.Execute(ctx, f.owner, run.ID, run.Revision, invocation, nil)
	resourceOK(t, err)
	if !execution.CapacityReleased || execution.Completion.Outcome != tracking.HarnessSucceeded {
		t.Fatalf("fixture did not finish successfully: %+v", execution)
	}
	run, err = f.local.GetRun(f.owner, run.ID)
	resourceOK(t, err)
	report, err := f.worker.readBuildReport(ctx, run, f.commit, bundle.Worktree, *execution.Completion)
	resourceOK(t, err)
	return run, report, execution
}

func TestBuildRecoveryRetainsExistingReportOnly(t *testing.T) {
	for _, scenario := range []string{"original version", "same title and provenance at unrelated ID", "damaged content"} {
		t.Run(scenario, func(t *testing.T) {
			f := makeDaemonBuildFixture(t)
			run, report, execution := f.stoppedBuildReport(t)
			body, err := json.Marshal(report)
			resourceOK(t, err)
			artifacts := f.worker.runner.artifacts
			draft := tracking.ArtifactDraft{Title: "Build implementation evidence", Provenance: tracking.Provenance{
				Source: tracking.SourceHarness, Author: run.HarnessAdapter, Reference: string(run.ID),
			}}
			other, err := artifacts.CreateArtifact(f.owner, run.TaskID, draft, strings.NewReader("unrelated content"))
			resourceOK(t, err)
			if scenario != "same title and provenance at unrelated ID" {
				written, err := artifacts.WriteBuildEvidence(run, body)
				resourceOK(t, err)
				_, err = artifacts.AppendArtifact(f.owner, run.TaskID, written.ID, draft, strings.NewReader("later user content"))
				resourceOK(t, err)
			}
			if scenario == "damaged content" {
				dir := filepath.Join(f.data, "artifacts")
				blobs, err := os.ReadDir(dir)
				resourceOK(t, err)
				var damaged int
				for _, blob := range blobs {
					path := filepath.Join(dir, blob.Name())
					data, err := os.ReadFile(path)
					resourceOK(t, err)
					if bytes.Equal(data, body) {
						data[0] ^= 1
						resourceOK(t, os.WriteFile(path, data, 0600))
						damaged++
					}
				}
				if damaged != 1 {
					t.Fatalf("damaged %d normalized reports", damaged)
				}
			}

			before, err := artifacts.ListArtifacts(f.owner, run.TaskID, tracking.PageRequest{})
			resourceOK(t, err)
			for range 2 {
				resourceOK(t, f.worker.reconcile(t.Context()))
			}
			after, err := artifacts.ListArtifacts(f.owner, run.TaskID, tracking.PageRequest{})
			resourceOK(t, err)
			if !slices.Equal(after.Items, before.Items) {
				t.Fatal("recovery changed immutable evidence inventory")
			}
			inbox, err := f.local.ListInboxEntries(f.owner, tracking.InboxFilter{}, tracking.PageRequest{})
			resourceOK(t, err)
			want := investigationOutputRefs(*execution.Completion)
			if scenario == "original version" {
				want = append([]tracking.InboxArtifactRef{{ID: tracking.ArtifactID(run.ClaimID), Version: 1}}, want...)
			}
			if len(inbox.Items) != 1 || !slices.Equal(inbox.Items[0].Artifacts, want) {
				t.Fatalf("recovery linked the wrong artifacts (unrelated report ID %s): %+v", other.ID, inbox)
			}
		})
	}
}

func TestBuildRetainsNativeWorkspaceUntilFinalization(t *testing.T) {
	f := makeDaemonBuildFixture(t)
	run, _, execution := f.stoppedBuildReport(t)
	_, _, err := f.local.FindNativeTarget(f.owner, run.TaskID, run.ID)
	resourceError(t, err, tracking.ErrNativeMissing)

	target := tracking.NativeTarget{ProjectID: f.owner, TaskID: run.TaskID, RunID: run.ID, Adapter: execution.Adapter,
		SessionID: execution.Completion.Result.Continuation.SessionID, ResourceRevision: execution.ResourceRevision}
	_, err = f.local.RecordNativeLaunch(target, run.ID)
	resourceError(t, err, tracking.ErrNativeMissing)

	const builds = "execution.builds"
	key := string(run.ID)
	good, err := f.db.Get(builds, key)
	resourceOK(t, err)
	resourceOK(t, f.db.Write([]store.Change{{Namespace: builds, Key: key, Value: []byte("damaged")}},
		[]store.NewEvent{{Namespace: "fixture"}}))
	_, _, err = f.local.FindNativeTarget(f.owner, run.TaskID, run.ID)
	resourceError(t, err, store.ErrCorrupt)
	resourceOK(t, f.db.Write([]store.Change{{Namespace: builds, Key: key, Value: good}},
		[]store.NewEvent{{Namespace: "fixture"}}))

	resourceOK(t, f.local.FinishBuild(f.owner, run.ID, tracking.BuildResult{Outcome: tracking.BuildFailed, Message: "Retain failed run."}))
	found, _, err := f.local.FindNativeTarget(f.owner, run.TaskID, run.ID)
	resourceOK(t, err)
	if found != target {
		t.Fatalf("terminal Build selected a different continuation: %+v", found)
	}
	_, err = f.local.RecordNativeLaunch(found, run.ID)
	resourceOK(t, err)
}

func TestBuildDraftRespectsStopAtDispatchFence(t *testing.T) {
	for _, boundary := range []string{"before fence", "during POST", "preflight failed", "damaged build journal"} {
		t.Run(boundary, func(t *testing.T) {
			f := makeDaemonBuildFixture(t)
			ctx := t.Context()
			run, report, execution := f.stoppedBuildReport(t)
			row, err := f.local.GetBuild(f.owner, run.ID)
			resourceOK(t, err)
			git, err := openBuildGit(ctx, f.data, f.worker.cfg.BuildTransport, f.spec, testBuildToken)
			resourceOK(t, err)
			defer git.close()
			head, tree, err := f.worker.buildTree(ctx, run, row, report, git, execution.FinishedAt)
			resourceOK(t, err)
			body, err := json.Marshal(report)
			resourceOK(t, err)
			artifact, err := f.worker.runner.artifacts.WriteBuildEvidence(run, body)
			resourceOK(t, err)
			row.Candidate = tracking.BuildCandidate{Head: head, Tree: tree,
				Report: tracking.InboxArtifactRef{ID: artifact.ID, Version: artifact.Version}}
			resourceOK(t, f.local.FenceBuildPush(f.owner, run.ID, row.Candidate))
			resourceOK(t, git.push(ctx, row))

			var posts atomic.Int32
			var stopped atomic.Bool
			stop := func(w http.ResponseWriter) bool {
				if stopped.Swap(true) {
					return true
				}
				task, err := f.local.GetTask(f.owner, run.TaskID)
				if err == nil {
					_, _, err = f.local.RecordHumanDecision(f.owner, run.TaskID, task.Revision,
						tracking.DecisionInput{Action: tracking.Stop, Actor: "Fixture operator", Plan: task.Plan})
				}
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusInternalServerError)
				}
				return err == nil
			}

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				const prefix = "/repos/fixture/build"
				const repo = `{"id":24,"full_name":"fixture/build"}`
				switch {
				case r.Method == http.MethodPost || r.URL.Path == prefix+"/pulls/7":
					var draft struct{ Title, Body string }
					if r.Method == http.MethodPost {
						posts.Add(1)
						if err := json.NewDecoder(r.Body).Decode(&draft); err != nil {
							t.Error(err)
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						if !stop(w) {
							return
						}
						w.WriteHeader(http.StatusCreated)
					}
					fmt.Fprintf(w, `{"id":73,"number":7,"state":"open","draft":true,"user":{"id":71},"title":%q,"body":%q,
						"head":{"ref":%q,"sha":%q,"repo":%s},"base":{"ref":"main","sha":%q,"repo":%s}}`,
						draft.Title, draft.Body, row.Branch, head, repo, f.commit, repo)
				case r.URL.Path == "/user":
					if boundary == "preflight failed" {
						w.WriteHeader(http.StatusUnauthorized)
						return
					}
					if boundary == "before fence" && !stop(w) {
						return
					}
					fmt.Fprint(w, `{"id":71}`)
				case r.URL.Path == prefix:
					fmt.Fprint(w, repo)
				case strings.HasPrefix(r.URL.Path, prefix+"/git/ref/"):
					ref := strings.TrimPrefix(r.URL.Path, prefix+"/git/ref/")
					sha := head
					if ref == "heads/main" {
						sha = f.commit
					}
					fmt.Fprintf(w, `{"ref":%q,"object":{"sha":%q,"type":"commit"}}`, "refs/"+ref, sha)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			f.worker.cfg.BuildTransport.API = server.URL
			upstream, err := f.worker.connectBuild(f.spec.SCM)
			resourceOK(t, err)
			if boundary == "damaged build journal" {
				resourceOK(t, f.db.Write([]store.Change{{Namespace: "execution.builds", Key: string(run.ID), Value: []byte("damaged")}},
					[]store.NewEvent{{Namespace: "fixture"}}))
			}
			err = f.worker.finishBuildPublication(ctx, run, row, report, git, upstream,
				tracking.BuildResult{Outcome: tracking.BuildFailed, Message: "Fixture"}, false)
			if boundary == "damaged build journal" {
				resourceError(t, err, store.ErrCorrupt)
				if posts.Load() != 0 {
					t.Fatal("draft dispatched with damaged Build journal")
				}
				return
			}
			resourceOK(t, err)
			resourceOK(t, f.worker.reconcile(ctx))
			final, err := f.local.GetBuild(f.owner, run.ID)
			resourceOK(t, err)
			task, err := f.local.GetTask(f.owner, run.TaskID)
			resourceOK(t, err)
			if boundary == "during POST" {
				if posts.Load() != 1 || !final.DraftFenced || final.Publication.Status != publication.Confirmed ||
					final.Publication.Receipt.Evidence != scm.CreatedPublication || final.Publication.Receipt.PullID != 73 {
					t.Fatalf("authorized POST or durable creation evidence missing: %+v, posts %d", final, posts.Load())
				}
			} else if posts.Load() != 0 || final.DraftFenced || final.Publication != (publication.Result{}) {
				t.Fatalf("read-only preparation gained dispatch authority: %+v, posts %d", final, posts.Load())
			}
			if task.Phase != tracking.PhaseBuild || task.Stopped != (boundary != "preflight failed") {
				t.Fatalf("unexpected task state: %+v", task)
			}
		})
	}
}
