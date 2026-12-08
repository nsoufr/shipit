package daemon

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestMergeDaemonTargetAndDispatchFences(t *testing.T) {
	for _, scenario := range []string{"explicit task", "no target task", "task changed", "unsafe identity", "credential echo",
		"binding changed", "unavailable", "stale provider response", "wrong registration", "bad configuration", "read only reconcile",
		"no git binding", "corrupt git binding", "no pull link", "no credential", "corrupt journal", "merge credential echo", "corrupt reconciliation ledger"} {
		t.Run(scenario, func(t *testing.T) {
			f := newQADaemonFixture(t)
			w := f.worker(t)
			local := w.runner.resources.local
			raw, err := os.ReadFile(f.cfg.ConfigFile)
			check(t, err)
			var checkReads, writes atomic.Int32
			var vanished, closed, corrupted atomic.Bool
			sha := f.head
			mergedSHA := strings.Repeat("d", 40)
			var cfg Config
			server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					_, _ = fmt.Fprint(rw, `{"id":71}`)
				case "/repos/fixture/qa":
					id := 24
					if scenario == "unsafe identity" {
						id = 99
					}
					_, _ = fmt.Fprintf(rw, `{"id":%d,"full_name":"fixture/qa"}`, id)
				case "/repos/fixture/qa/pulls/1":
					if vanished.Load() || scenario == "unavailable" {
						rw.WriteHeader(http.StatusNotFound)
						return
					}
					state, fields := "open", `"merged":false`
					if closed.Load() {
						if scenario == "corrupt reconciliation ledger" && !corrupted.Swap(true) {
							err := w.db.Write([]store.Change{{Namespace: "pr.merge." + string(f.owner), Key: "1", Value: []byte("{}")}},
								[]store.NewEvent{{Namespace: "fixture"}})
							if err != nil {
								t.Error(err)
							}
						}
						state, fields = "closed", fmt.Sprintf(`"merged":true,"merge_commit_sha":%q,"merged_by":{"id":93},"merged_at":"2026-01-01T10:00:00Z"`, mergedSHA)
					}
					_, _ = fmt.Fprintf(rw, `{"id":42,"number":1,"state":%q,%s,"title":"Change","body":"Requirements","user":{"id":72,"login":"contributor"},"draft":false,
						"mergeable":true,"mergeable_state":"clean","head":{"ref":"contributor","sha":%q,"repo":{"id":25,"full_name":"fork/qa"}},
						"base":{"ref":"main","sha":%q,"repo":{"id":24,"full_name":"fixture/qa"}}}`, state, fields, sha, f.commit)
				case "/repos/fixture/qa/rules/branches/main":
					if checkReads.Add(1) == 1 {
						switch scenario {
						case "task changed":
							current, err := local.GetTask(f.owner, f.task.ID)
							if err == nil {
								_, _, err = local.RecordHumanDecision(f.owner, current.ID, current.Revision, tracking.DecisionInput{
									Action: tracking.Stop, Actor: "Fixture operator", PR: current.PR,
								})
							}
							if err != nil {
								t.Error(err)
							}
						case "binding changed":
							if err := os.WriteFile(f.cfg.ConfigFile, []byte(strings.Replace(string(raw), `"author_id":71`, `"author_id":72`, 1)), 0600); err != nil {
								t.Error(err)
							}
						}
					}
					_, _ = fmt.Fprint(rw, `[]`)
				case "/repos/fixture/qa/branches/main":
					_, _ = fmt.Fprint(rw, `{"name":"main","protected":false}`)
				case "/repos/fixture/qa/commits/" + sha + "/check-runs":
					_, _ = fmt.Fprint(rw, `{"total_count":0,"check_runs":[]}`)
				case "/repos/fixture/qa/commits/" + sha + "/status":
					_, _ = fmt.Fprintf(rw, `{"sha":%q,"total_count":0,"state":"pending","statuses":[]}`, sha)
				case "/repos/fixture/qa/pulls/1/merge":
					writes.Add(1)
					if r.Method != http.MethodPut {
						t.Errorf("unexpected request method: %s", r.Method)
					}
					if scenario == "read only reconcile" || scenario == "corrupt reconciliation ledger" {
						panic(http.ErrAbortHandler)
					}
					_, _ = fmt.Fprintf(rw, `{"merged":true,"sha":%q}`, mergedSHA)
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
					rw.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			cfg = f.cfg
			cfg.BuildTransport.API = server.URL
			w.cfg = cfg
			p := mergeRequest{Target: string(f.task.ID), ProjectID: f.owner, Force: true}
			var want error
			switch scenario {
			case "no git binding", "corrupt git binding":
				change := store.Change{Namespace: "project.repositories", Key: string(f.owner), Delete: scenario == "no git binding"}
				want = ErrPRBinding
				if !change.Delete {
					change.Value = []byte("../outside")
					want = store.ErrCorrupt
				}
				check(t, w.db.Write([]store.Change{change}, []store.NewEvent{{Namespace: "fixture"}}))
			case "corrupt journal":
				check(t, w.db.Write([]store.Change{{Namespace: "pr.merge." + string(f.owner), Key: "1", Value: []byte("{}")}},
					[]store.NewEvent{{Namespace: "fixture"}}))
				want = store.ErrCorrupt
			case "no pull link":
				created, err := local.CreateTask(f.owner, tracking.NewTask{Title: "Unlinked report"})
				check(t, err)
				p.Target, want = string(created.ID), ErrPRBinding
			case "no credential":
				t.Setenv("SHIPIT_BUILD_TOKEN_QA", "")
				want = ErrPRBinding
			case "no target task":
				p.Target = strings.Repeat("b", 32)
				want = tracking.ErrNotFound
			case "task changed":
				want = tracking.ErrConflict
			case "unsafe identity", "unavailable":
				want = ErrPRProvider
			case "merge credential echo":
				closed.Store(true)
				t.Setenv("SHIPIT_BUILD_TOKEN_QA", mergedSHA)
				want = ErrPRProvider
			case "credential echo":
				t.Setenv("SHIPIT_BUILD_TOKEN_QA", f.head)
				want = ErrPRProvider
			case "binding changed", "bad configuration", "wrong registration":
				want = ErrPRBinding
				if scenario == "bad configuration" {
					check(t, os.WriteFile(cfg.ConfigFile, []byte("damaged"), 0600))
				} else if scenario == "wrong registration" {
					p.ProjectID = project.ID(strings.Repeat("d", 64))
					p.Target = "https://github.com/fixture/qa/pull/1"
				}
			case "stale provider response":
				next := tracking.PRObservation{
					Pull: scm.PullRequest{Repository: scm.Repository{Owner: "fixture", Name: "qa", ID: 24}, Number: 1}, PullID: 42,
					Head: f.head, Base: f.commit, State: tracking.PRPending, ProviderUpdatedAt: time.Now().Add(time.Minute),
				}
				check(t, local.RecordPRObservation(t.Context(), f.task, tracking.PRObservation{}, next, nil))
				want = tracking.ErrConflict
			}
			result, err := mergePR(t.Context(), local, cfg, p)
			if want != nil {
				wantError(t, err, want)
				if writes.Load() != 0 {
					t.Fatal("failed authority fired a remote write")
				}
				if scenario == "corrupt journal" {
					settings, err := config.Load(cfg.ConfigFile)
					check(t, err)
					binding, _ := settings.BuildBinding(f.owner)
					wantError(t, w.reconcileProjectMerges(t.Context(), f.owner, binding), store.ErrCorrupt)
					wantError(t, w.observePulls(t.Context()), store.ErrCorrupt)
				}
				return
			}
			check(t, err)
			if result.TaskID != f.task.ID || writes.Load() != 1 {
				t.Fatalf("exact task target did not dispatch once: %+v", result)
			}
			if scenario == "explicit task" {
				if result.ResultRevision != mergedSHA || !result.Merged() {
					t.Fatalf("missing merge receipt: %+v", result)
				}
				return
			}

			settings, err := config.Load(cfg.ConfigFile)
			check(t, err)
			binding, _ := settings.BuildBinding(f.owner)
			if result.Status != tracking.MergeUncertain || result.Merged() {
				t.Fatalf("lost response fabricated success: %+v", result)
			}
			vanished.Store(true)
			repeat, err := mergePR(t.Context(), local, cfg, p)
			check(t, err)
			if repeat.Version != result.Version || repeat.Merged() {
				t.Fatalf("missing provider evidence changed outcome: %+v", repeat)
			}
			check(t, w.reconcileProjectMerges(t.Context(), f.owner, binding))
			differentActor := binding
			differentActor.AuthorID++
			check(t, w.reconcileProjectMerges(t.Context(), f.owner, differentActor))
			vanished.Store(false)
			closed.Store(true)
			if scenario == "corrupt reconciliation ledger" {
				wantError(t, w.reconcileProjectMerges(t.Context(), f.owner, binding), store.ErrCorrupt)
				return
			}
			check(t, w.reconcileProjectMerges(t.Context(), f.owner, binding))
			check(t, w.reconcileProjectMerges(t.Context(), f.owner, binding))
			cancelled, cancel := context.WithCancel(t.Context())
			cancel()
			wantError(t, w.reconcileProjectMerges(cancelled, f.owner, binding), context.Canceled)
			persisted, err := local.ListMerges(f.owner, tracking.PageRequest{})
			check(t, err)
			if len(persisted.Items) != 1 || !persisted.Items[0].Merged() || persisted.Items[0].MergerID != 93 ||
				persisted.Items[0].ResultRevision != "" || persisted.Items[0].Scope.AuthorID != 71 || writes.Load() != 1 {
				t.Fatalf("observed merge claimed provider write causality: %+v", persisted)
			}
		})
	}
}

func TestMergeDaemonValidationAndRejectionKinds(t *testing.T) {
	f := newResourceFixture(t)
	for _, p := range []mergeRequest{{Target: "https://evil.example/fixture/qa/pull/1"},
		{Target: strings.Repeat("b", 32)}, {Target: "https://github.com/fixture/qa/pull/1", ProjectID: "invalid"}} {
		_, err := mergePR(t.Context(), f.local, Config{}, p)
		wantError(t, err, tracking.ErrInvalid)
	}
	_, code := dispatchTracking(t.Context(), f.local, request{Method: prMergeMethod, Params: jsontext.Value(`{"target":null}`)})
	if code != codeInvalidRequest {
		t.Fatalf("invalid target RPC got %v", code)
	}
	_, code = dispatchTracking(t.Context(), f.local, request{Method: prMergeMethod, Params: jsontext.Value(`{"target":"invalid"}`)})
	if code != codeInvalidInput {
		t.Fatalf("invalid target got %v", code)
	}
	if safeMergeRead(scm.Observation{Head: scm.Revision{SHA: "contains-test-token"}}, "test-token") {
		t.Fatal("credential was retained in merge metadata")
	}
	kind, status, rejected := mergeRejection(context.Canceled)
	if kind != scm.Transport || status != 0 || rejected {
		t.Fatal("cancellation was treated as definitive")
	}
	for _, test := range []struct {
		code       int
		kind       scm.ErrorKind
		definitive bool
	}{{http.StatusConflict, scm.Protocol, true}, {http.StatusForbidden, scm.Permission, true},
		{http.StatusAccepted, scm.Protocol, false}, {http.StatusGatewayTimeout, scm.Transport, false},
		{0, scm.Rejected, true}} {
		kind, status, rejected := mergeRejection(&scm.Error{Kind: test.kind, HTTPStatus: test.code})
		if kind != test.kind || status != test.code || rejected != test.definitive {
			t.Errorf("unexpected rejection classification: %s %d %v", kind, status, rejected)
		}
	}
}

// This follows the real native QA pipeline before testing an explicit normal
// merge. The synthetic SCM withholds merge readiness until the actual command.
func TestMergeWithNativeQAAndCurrentSource(t *testing.T) {
	f := prepareQADaemonFixture(t, correctnessFixtureReport, true)
	enableCorrectnessFixture(t, f)
	enableSpecializedFixture(t, f, tracking.QAApplicability)
	var drift, merged atomic.Bool
	var writes atomic.Int32
	provider, err := url.Parse(f.cfg.BuildTransport.API)
	check(t, err)
	upstream := httputil.NewSingleHostReverseProxy(provider)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const repo = "/repos/fixture/qa"
		switch r.URL.Path {
		case repo + "/pulls/1":
			body := correctnessFixtureReport
			if drift.Load() {
				body = "Changed requirements on the same head."
			}
			state, fields := "open", `"merged":false`
			if merged.Load() {
				state, fields = "closed", fmt.Sprintf(`"merged":true,"merge_commit_sha":%q`, f.commit)
			}
			_, _ = fmt.Fprintf(w, `{"id":42,"number":1,"state":%q,%s,"title":"Contributed change","body":%q,"user":{"id":72,"login":"contributor"},
				"draft":false,"mergeable":true,"mergeable_state":"clean","head":{"ref":"contributor","sha":%q,"repo":{"id":25,"full_name":"fork/qa"}},
				"base":{"ref":"main","sha":%q,"repo":{"id":24,"full_name":"fixture/qa"}}}`, state, fields, body, f.head, f.commit)
		case repo + "/rules/branches/main":
			_, _ = fmt.Fprint(w, `[]`)
		case repo + "/branches/main":
			_, _ = fmt.Fprint(w, `{"name":"main","protected":false}`)
		case repo + "/commits/" + f.head + "/check-runs":
			_, _ = fmt.Fprint(w, `{"total_count":0,"check_runs":[]}`)
		case repo + "/commits/" + f.head + "/status":
			_, _ = fmt.Fprintf(w, `{"sha":%q,"total_count":0,"state":"pending","statuses":[]}`, f.head)
		case repo + "/pulls/1/merge":
			writes.Add(1)
			var payload map[string]string
			if r.Method != http.MethodPut || json.NewDecoder(r.Body).Decode(&payload) != nil || len(payload) != 1 || payload["sha"] != f.head {
				t.Error("normal merge did not use the one expected-head PUT")
			}
			merged.Store(true)
			_, _ = fmt.Fprintf(w, `{"merged":true,"sha":%q}`, f.commit)
		default:
			upstream.ServeHTTP(w, r)
		}
	}))
	defer server.Close()
	f.cfg.BuildTransport.API = server.URL
	w := f.worker(t)
	local := w.runner.resources.local
	const target = "https://github.com/fixture/qa/pull/1"
	intake, err := reviewPR(t.Context(), local, f.cfg, prReviewRequest{URL: target, ProjectID: f.owner})
	check(t, err)
	f.task = intake.Task
	_, err = local.EnableProjectExecution(f.owner, 0, "Fixture operator")
	check(t, err)
	var group sync.WaitGroup
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	baseline, err := local.LatestQABaseline(f.owner, f.task.ID)
	check(t, err)
	if baseline.Outcome != tracking.QABaselineSucceeded {
		t.Fatalf("native baseline did not pass: %+v", baseline)
	}
	report := fixtureCorrectnessReport(f.head, f.commit, baseline.RunID)
	w.cfg.nativeCodexPath = nativeFixturePath(t, investigationCodexProbe+"/bin/cat >/dev/null\nprintf '%s' "+
		codexShellLiteral(correctnessFixtureAnswer(t, report, correctnessFixtureThread))+"\n")
	check(t, w.schedule(t.Context(), &group))
	group.Wait()
	review, err := local.LatestQACorrectness(f.owner, f.task.ID)
	check(t, err)
	applicability := fixtureSpecializedReport(f, tracking.QAApplicability, baseline.RunID, review.RunID)
	applicability.Facets = fixtureSpecializedFacets("not_applicable", "not_applicable", "not_applicable")
	runSpecializedFixture(t, &w, f, tracking.QAApplicability, applicability, specializedThread, "", 0, "", "")
	task, err := local.GetTask(f.owner, f.task.ID)
	check(t, err)
	settings, err := config.Load(f.cfg.ConfigFile)
	check(t, err)
	check(t, w.finalizeQATask(t.Context(), settings, task))
	current, err := local.GetTask(f.owner, task.ID)
	check(t, err)
	if current.Phase != tracking.PhaseShip || writes.Load() != 0 {
		t.Fatalf("QA did not advance to Ship without merging: %+v", current)
	}
	request := mergeRequest{Target: target, ProjectID: f.owner}
	drift.Store(true)
	blocked, err := mergePR(t.Context(), local, f.cfg, request)
	check(t, err)
	if blocked.Status != tracking.MergeLocalBlock || writes.Load() != 0 {
		t.Fatalf("stale source authorized normal merge: %+v", blocked)
	}
	drift.Store(false)
	normal, err := mergePR(t.Context(), local, f.cfg, request)
	check(t, err)
	if normal.Status != tracking.MergeConfirmed || normal.Force || normal.ResultRevision != f.commit ||
		normal.TaskID != task.ID || writes.Load() != 1 {
		t.Fatalf("explicit normal merge lost its source or receipt: %+v", normal)
	}
	check(t, w.observePulls(t.Context()))
	after, err := local.GetTask(f.owner, task.ID)
	check(t, err)
	seen, err := local.GetPRObservation(f.owner, task.ID)
	check(t, err)
	if after.Phase != tracking.PhaseShip || after.OriginalReport != intake.Task.OriginalReport ||
		after.DecisionVersion != intake.Task.DecisionVersion || seen.Merge.Revision != f.commit {
		t.Fatalf("merge changed original workflow authority or lost lifecycle evidence: %+v %+v", after, seen)
	}
}
