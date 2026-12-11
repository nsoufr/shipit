package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/contribyard/shipit/internal/scm"
)

func TestMergeProviderReadinessAndNormalRequest(t *testing.T) {
	head, testMerge := strings.Repeat("a", 40), strings.Repeat("b", 40)
	repo := "/repos/fixture/shipit"
	for _, test := range []struct {
		name, mode string
		wants      []string
	}{
		{"active rules and classic protection", "pass", []string{"passed", "passed", "passed", "passed"}},
		{"nonrequired failure", "nonrequired", []string{"passed", "passed"}},
		{"test merge commit takes precedence", "test-merge", []string{"passed", "passed", "missing", "passed"}},
		{"unavailable classic configuration", "classic-missing", []string{"passed", "unknown", "passed"}},
		{"classic protection without checks", "no-classic-checks", []string{"passed", "passed"}},
		{"active rules inaccessible", "rules-unavailable", []string{"passed", "unknown"}},
		{"malformed classic configuration", "classic-broken", []string{"passed", "unknown", "passed"}},
		{"unsupported workflow rule", "workflow", []string{"passed", "unknown"}},
		{"missing app provenance", "wrong-app", []string{"passed", "passed", "missing", "passed"}},
		{"unavailable check list", "evidence-missing", []string{"passed", "passed", "unknown", "unknown", "unknown"}},
		{"not ready", "draft", []string{"blocked", "passed"}},
		{"unknown readiness", "pending", []string{"unknown", "passed"}},
		{"active-rule pagination", "paginated", []string{"passed", "passed", "passed", "passed"}},
		{"branch path escapes slash", "slash-branch", []string{"passed", "passed", "passed", "passed"}},
		{"credential echoed in test merge", "secret-test-merge", nil},
		{"credential echoed in base branch", "secret-base-branch", nil},
		{"invalid active rules link", "bad-link", []string{"passed", "unknown"}},
		{"invalid empty continuing page", "empty-page", []string{"passed", "unknown"}},
		{"exhausted active rules pages", "many-pages", []string{"passed", "unknown"}},
		{"missing required checks parameters", "missing-parameters", []string{"passed", "unknown"}},
		{"unsafe required context", "secret-rule", []string{"passed", "unknown"}},
		{"too many required contexts", "too-many", nil},
		{"unavailable branch", "branch-missing", []string{"passed", "unknown"}},
		{"duplicate classic context after ruleset", "duplicate", []string{"passed", "passed", "passed"}},
		{"merged", "merged", nil},
		{"closed unmerged", "closed", nil},
		{"malformed closed pull", "bad-closed", nil},
		{"unavailable pull", "bad-pull", nil},
		{"lost second metadata read", "last-unavailable", nil},
		{"head race", "head-race", nil},
		{"lost reply", "lost", []string{"passed", "passed"}},
		{"negative reply", "negative", []string{"passed", "passed"}},
		{"malformed reply", "malformed", []string{"passed", "passed"}},
		{"forbidden", "forbidden", []string{"passed", "passed"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			mode := test.mode
			var pullReads, writes atomic.Int32
			branch := "main"
			switch mode {
			case "slash-branch":
				branch = "release/main"
			case "secret-base-branch":
				branch = "release/fixture-token"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/user":
					_, _ = fmt.Fprint(w, `{"id":42}`)
				case repo:
					_, _ = fmt.Fprint(w, `{"id":15,"full_name":"fixture/shipit"}`)
				case repo + "/pulls/1":
					readNumber := pullReads.Add(1)
					current := head
					fields := `"state":"open","merged":false,"draft":false,"mergeable":true,"mergeable_state":"clean"`
					switch mode {
					case "draft":
						fields = strings.Replace(fields, "draft\":false", "draft\":true", 1)
					case "pending":
						fields = `"state":"open","merged":false,"draft":false`
					case "merged":
						fields = `"state":"closed","merged":true,"merge_commit_sha":"` + testMerge + `"`
					case "closed":
						fields = `"state":"closed","merged":false`
					case "bad-closed":
						fields = `"state":"closed","merged":true`
					case "bad-pull":
						w.WriteHeader(http.StatusNotFound)
						return
					case "test-merge", "secret-test-merge":
						fields += `,"merge_commit_sha":"` + testMerge + `"`
					case "last-unavailable":
						if readNumber == 2 {
							w.WriteHeader(http.StatusNotFound)
							return
						}
					case "head-race":
						if readNumber == 2 {
							current = testMerge
						}
					}
					_, _ = fmt.Fprintf(w, `{"id":2,"number":1,%s,"user":{"id":9,"login":"fixture"},"title":"Review","body":"Example","head":{"ref":"fix","sha":%q,"repo":{"id":15,"full_name":"fixture/shipit"}},"base":{"ref":%q,"sha":%q,"repo":{"id":15,"full_name":"fixture/shipit"}}}`, fields, current, branch, head)
				case repo + "/branches/" + branch:
					if mode == "slash-branch" && !strings.HasSuffix(r.URL.EscapedPath(), "release%2Fmain") {
						t.Error("branch was not escaped as one segment")
					}
					if mode == "branch-missing" {
						w.WriteHeader(http.StatusNotFound)
						return
					}
					protected := mode == "pass" || mode == "classic-missing" || mode == "classic-broken" ||
						mode == "no-classic-checks" || mode == "test-merge" || mode == "wrong-app" || mode == "evidence-missing" || mode == "duplicate"
					_, _ = fmt.Fprintf(w, `{"name":%q,"protected":%t}`, branch, protected)
				case repo + "/branches/" + branch + "/protection":
					switch mode {
					case "classic-missing":
						w.WriteHeader(http.StatusForbidden)
					case "no-classic-checks":
						_, _ = fmt.Fprint(w, "{}")
					case "classic-broken":
						_, _ = fmt.Fprint(w, `{"required_status_checks":{}}`)
					case "duplicate":
						_, _ = fmt.Fprint(w, `{"required_status_checks":{"contexts":["CI"],"checks":[{"context":"CI","app_id":7}]}}`)
					default:
						_, _ = fmt.Fprint(w, `{"required_status_checks":{"contexts":["CI","release"],"checks":[{"context":"CI","app_id":7}]}}`)
					}
				case repo + "/rules/branches/" + branch:
					ci := `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"CI","integration_id":7}]}}]`
					switch mode {
					case "pass", "classic-missing", "classic-broken", "test-merge", "wrong-app", "evidence-missing", "duplicate":
						_, _ = fmt.Fprint(w, ci)
					case "rules-unavailable":
						w.WriteHeader(http.StatusForbidden)
					case "workflow":
						_, _ = fmt.Fprint(w, `[{"type":"workflows"}]`)
					case "missing-parameters":
						_, _ = fmt.Fprint(w, `[{"type":"required_status_checks"}]`)
					case "secret-rule":
						_, _ = fmt.Fprint(w, `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"fixture-token"}]}}]`)
					case "too-many":
						contexts := make([]string, 102)
						for i := range contexts {
							contexts[i] = fmt.Sprintf(`{"context":"check-%d"}`, i)
						}
						_, _ = fmt.Fprint(w, `[{"type":"required_status_checks","parameters":{"required_status_checks":[`+strings.Join(contexts, ",")+`]}}]`)
					case "paginated", "slash-branch", "bad-link", "empty-page", "many-pages":
						page := r.URL.Query().Get("page")
						host := "http://" + r.Host
						if mode == "bad-link" {
							host = "https://untrusted.invalid"
						}
						if page == "1" || mode == "many-pages" {
							var n int
							_, _ = fmt.Sscanf(page, "%d", &n)
							w.Header().Set("Link", fmt.Sprintf(`<%s%s?page=%d&per_page=100>; rel="next"`, host, r.URL.EscapedPath(), n+1))
						}
						if (mode == "paginated" || mode == "slash-branch") && page == "1" {
							_, _ = fmt.Fprint(w, ci)
						} else if mode == "paginated" || mode == "slash-branch" {
							_, _ = fmt.Fprint(w, `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"release"}]}}]`)
						} else if mode == "many-pages" {
							_, _ = fmt.Fprint(w, `[{"type":"pull_request"}]`)
						} else {
							_, _ = fmt.Fprint(w, "[]")
						}
					default:
						_, _ = fmt.Fprint(w, "[]")
					}
				case repo + "/commits/" + head + "/check-runs", repo + "/commits/" + testMerge + "/check-runs":
					if mode == "evidence-missing" {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					if strings.Contains(r.URL.Path, testMerge) {
						_, _ = fmt.Fprint(w, `{"total_count":0,"check_runs":[]}`)
						return
					}
					name, result, app := "CI", "success", 7
					if mode == "nonrequired" {
						name, result = "unrelated", "failure"
					}
					if mode == "wrong-app" {
						app = 8
					}
					_, _ = fmt.Fprintf(w, `{"total_count":1,"check_runs":[{"id":33,"name":%q,"head_sha":%q,"status":"completed","conclusion":%q,"app":{"id":%d}}]}`, name, head, result, app)
				case repo + "/commits/" + head + "/status", repo + "/commits/" + testMerge + "/status":
					sha := head
					if strings.Contains(r.URL.Path, testMerge) {
						sha = testMerge
					}
					_, _ = fmt.Fprintf(w, `{"sha":%q,"state":"success","total_count":1,"statuses":[{"id":4,"context":"release","state":"success"}]}`, sha)
				case repo + "/pulls/1/merge":
					writes.Add(1)
					if r.Method != http.MethodPut || r.URL.RawQuery != "" {
						t.Errorf("unexpected provider operation %s %s", r.Method, r.URL)
					}
					switch mode {
					case "lost":
						panic(http.ErrAbortHandler)
					case "negative":
						_, _ = fmt.Fprint(w, `{"merged":false}`)
					case "malformed":
						_, _ = fmt.Fprint(w, `{"merged":true,"sha":"bad"}`)
					case "forbidden":
						w.WriteHeader(http.StatusForbidden)
					default:
						_, _ = fmt.Fprintf(w, `{"sha":%q,"merged":true}`, testMerge)
					}
				default:
					t.Errorf("unexpected endpoint: %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			token := "fixture-token"
			if mode == "secret-test-merge" {
				token = testMerge
			}
			p, err := NewPublisher(server.URL, 42, func() string { return token })
			if err != nil {
				t.Fatal(err)
			}
			pull := scm.PullRequest{Repository: scm.Repository{ID: 15, Owner: "fixture", Name: "shipit"}, Number: 1}
			if mode == "bad-pull" {
				pull.Number = 0
			}
			seen, source, gates, send, err := p.PrepareMerge(t.Context(), pull, true)
			switch mode {
			case "secret-base-branch":
				requirePublicationError(t, err, scm.Incoherent)
				if seen.ID != 0 || source != nil || len(gates) != 0 || send != nil || writes.Load() != 0 || pullReads.Load() != 1 {
					t.Fatal("credential-shaped branch was exposed or evaluated for a merge")
				}
				return
			case "bad-pull", "bad-closed", "head-race", "last-unavailable", "secret-test-merge":
				if err == nil || send != nil {
					t.Fatalf("invalid pull permitted dispatch: %v", err)
				}
				if mode == "bad-pull" {
					pull.Number = 1
					_, _, _, _, err = p.PrepareMerge(t.Context(), pull, false)
					requirePublicationError(t, err, scm.Unavailable)
				}
				return
			}
			if err != nil || seen.ID != 2 {
				t.Fatalf("lost trusted pull: %+v %v", seen, err)
			}
			if mode == "merged" || mode == "closed" {
				if send != nil || source != nil || (seen.Merge != nil) != (mode == "merged") {
					t.Fatalf("invalid closed pull handling: %+v", seen)
				}
				return
			}
			if source == nil || source.Title != "Review" {
				t.Fatalf("required current evidence missing: %+v", source)
			}
			var states []string
			for _, gate := range gates {
				states = append(states, gate.State)
			}
			if mode == "too-many" {
				if len(states) != 102 || states[1] != scm.MergeUnknown {
					t.Fatalf("unbounded rule evidence: %v", states)
				}
			} else if !reflect.DeepEqual(states, test.wants) {
				t.Fatalf("observed gates %+v, want %v", gates, test.wants)
			}
			if send == nil || writes.Load() != 0 {
				t.Fatal("preflight dispatched a provider write")
			}
			revision, err := send(t.Context())
			switch mode {
			case "lost":
				requirePublicationError(t, err, scm.Transport)
			case "negative":
				requirePublicationError(t, err, scm.Rejected)
			case "malformed":
				requirePublicationError(t, err, scm.Protocol)
			case "forbidden":
				requirePublicationError(t, err, scm.Permission)
			default:
				if err != nil || revision != testMerge {
					t.Fatalf("unconfirmed merge %q %v", revision, err)
				}
			}
			if writes.Load() != 1 {
				t.Fatalf("expected one request, got %d", writes.Load())
			}
		})
	}
}

func TestMergeRequiredCheckConclusions(t *testing.T) {
	success, skipped, neutral, failed := "success", "skipped", "neutral", "failure"
	appID := int64(7)
	required := mergeRequirement{Context: "CI", AppID: appID}
	check := scm.Check{ID: 2, Name: "CI", State: "completed", Conclusion: &success, AppID: &appID}
	for _, scenario := range []struct {
		name       string
		state      string
		conclusion *string
		status     string
		want       string
	}{
		{"successful check", "completed", &success, "", scm.MergePassed},
		{"skipped", "completed", &skipped, "", scm.MergePassed},
		{"neutral", "completed", &neutral, "", scm.MergePassed},
		{"queued", "queued", nil, "", scm.MergeBlocked},
		{"incomplete result", "completed", nil, "", scm.MergeBlocked},
		{"failed", "completed", &failed, "", scm.MergeBlocked},
		{"both must pass", "completed", &success, "pending", scm.MergeBlocked},
		{"status cannot establish app", "completed", &success, "success", scm.MergeUnknown},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			current := check
			current.State, current.Conclusion = scenario.state, scenario.conclusion
			var statuses []scm.CommitStatus
			if scenario.status != "" {
				statuses = []scm.CommitStatus{{Context: "different"}, {Context: "CI", State: scenario.status}}
			}
			if got := requiredCheckState(required, []scm.Check{current}, statuses); got != scenario.want {
				t.Errorf("got %s, want %s", got, scenario.want)
			}
		})
	}
}

func TestMergeCompetingCheckLineages(t *testing.T) {
	success, failed := "success", "failure"
	app, otherApp, suite, otherSuite := int64(7), int64(8), int64(84), int64(92)
	for _, test := range []struct {
		name             string
		oldApp, oldSuite *int64
		newApp, newSuite *int64
		earlier          *string
		want             string
	}{
		{"same suite all passed", &app, &suite, &app, &suite, &success, scm.MergePassed},
		{"same suite conflict", &app, &suite, &app, &suite, &failed, scm.MergeBlocked},
		{"distinct suites", &app, &suite, &app, &otherSuite, &failed, scm.MergeBlocked},
		{"older suite unknown", &app, nil, &app, &suite, &failed, scm.MergeBlocked},
		{"both suites unknown", &app, nil, &app, nil, &failed, scm.MergeBlocked},
		{"same suite but missing app", nil, &suite, nil, &suite, &failed, scm.MergeBlocked},
		{"different apps", &app, &suite, &otherApp, &suite, &failed, scm.MergeBlocked},
	} {
		t.Run(test.name, func(t *testing.T) {
			old := scm.Check{ID: 1, Name: "CI", State: "completed", Conclusion: test.earlier, AppID: test.oldApp, SuiteID: test.oldSuite}
			current := scm.Check{ID: 2, Name: "CI", State: "completed", Conclusion: &success, AppID: test.newApp, SuiteID: test.newSuite}
			required := mergeRequirement{Context: "CI"}
			for _, checks := range [][]scm.Check{{old, current}, {current, old}} {
				if got := requiredCheckState(required, checks, nil); got != test.want {
					t.Errorf("got %s, want %s", got, test.want)
				}
			}
		})
	}
}
