package github_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/scm/github"
)

const (
	reviewsPath  = pullPath + "/reviews"
	commentsPath = "/api/v3/repos/upstream/project/issues/8/comments"
	inlinePath   = pullPath + "/comments"
	checkPath    = "/api/v3/repos/upstream/project/commits/" + head + "/check-runs"
	statusPath   = "/api/v3/repos/upstream/project/commits/" + head + "/status"
)

type reply func(http.ResponseWriter, *http.Request)

func fixture(t *testing.T, patches map[string]reply) *github.Client {
	t.Helper()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handle := patches[r.URL.Path]; handle != nil {
			handle(w, r)
			return
		}
		switch r.URL.Path {
		case pullPath:
			encode(t, w, pr(head))
		case reviewsPath, commentsPath, inlinePath:
			encode(t, w, []any{})
		case checkPath:
			encode(t, w, map[string]any{"total_count": 0, "check_runs": []any{}})
		case statusPath:
			encode(t, w, map[string]any{"sha": head, "state": "pending", "total_count": 0, "statuses": []any{}})
		default:
			t.Errorf("unexpected request %s", r.URL.RequestURI())
			w.WriteHeader(http.StatusNotFound)
		}
	})
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	client, err := github.New(server.URL+"/api/v3", nil)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func response(t *testing.T, value any) reply {
	return func(w http.ResponseWriter, _ *http.Request) {
		encode(t, w, value)
	}
}

func checkError(t *testing.T, err error, kind scm.ErrorKind) *scm.Error {
	t.Helper()
	var s *scm.Error
	if !errors.As(err, &s) || s.Kind != kind {
		t.Fatalf("expected %q, got %v", kind, err)
	}
	return s
}

func TestPullLifecycle(t *testing.T) {
	for _, tt := range []struct {
		name     string
		state    any
		merged   any
		mergeSHA any
		kind     scm.ErrorKind
	}{
		{"confirmed merge", "closed", true, merge, ""},
		{"missing merge revision", "closed", true, nil, ""},
		{"closed without merge", "closed", false, merge, ""},
		{"unknown merge", "future", nil, merge, ""},
		{"missing lifecycle", nil, nil, nil, ""},
		{"inconsistent merge", "open", true, merge, scm.Incoherent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			value := pr(head)
			value["state"], value["merged"], value["merge_commit_sha"] = tt.state, tt.merged, tt.mergeSHA
			if tt.merged == true {
				value["merged_at"] = "2026-01-02T03:04:05Z"
				value["merged_by"] = map[string]any{"login": "maintainer", "id": 42}
			}
			client := fixture(t, map[string]reply{pullPath: response(t, value)})
			got, err := client.Observe(t.Context(), subject)
			if tt.kind != "" {
				checkError(t, err, tt.kind)
				if got.Merge != nil {
					t.Fatal("inconsistent response yielded a merge")
				}
				return
			}
			if err != nil || !got.Coherent || !got.Checks.Complete || len(got.Checks.Items) != 0 ||
				got.StatusState == nil || *got.StatusState != "pending" {
				t.Fatalf("incomplete observation: %+v, %v", got, err)
			}
			if (tt.state == nil && got.State != nil) || (tt.state != nil && (got.State == nil || *got.State != tt.state)) {
				t.Fatalf("state observation drifted: %+v", got.State)
			}
			switch tt.merged {
			case true:
				if got.Merge == nil || got.Merge.At == nil || got.Merge.Actor == nil || got.Merge.Actor.ID != 42 ||
					got.TestMergeSHA != nil ||
					(tt.mergeSHA == nil && got.Merge.SHA != nil) ||
					(tt.mergeSHA != nil && (got.Merge.SHA == nil || *got.Merge.SHA != tt.mergeSHA)) {
					t.Fatalf("incorrect actual merge: %+v", got.Merge)
				}
			case false:
				if got.Merge != nil || got.TestMergeSHA == nil || *got.TestMergeSHA != merge {
					t.Fatalf("incorrect test merge: %+v", got)
				}
			default:
				if got.Merge != nil || got.TestMergeSHA != nil || got.Merged != nil {
					t.Fatalf("inferred merge from unknown data: %+v", got)
				}
			}
		})
	}
}

func TestCoherenceReread(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(map[string]any)
	}{
		{"head", func(p map[string]any) { p["head"].(map[string]any)["sha"] = old }},
		{"base", func(p map[string]any) { p["base"].(map[string]any)["sha"] = old }},
		{"head repository", func(p map[string]any) { p["head"].(map[string]any)["repo"].(map[string]any)["id"] = 99 }},
		{"PR reassigned", func(p map[string]any) { p["id"] = 109 }},
		{"draft", func(p map[string]any) { p["draft"] = true }},
		{"closed", func(p map[string]any) { p["state"] = "closed" }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			count := 0
			pull := func(w http.ResponseWriter, _ *http.Request) {
				count++
				value := pr(head)
				if count > 1 {
					tt.change(value)
				}
				encode(t, w, value)
			}
			client := fixture(t, map[string]reply{pullPath: pull})
			got, err := client.Observe(t.Context(), subject)
			checkError(t, err, scm.Incoherent)
			if count != 2 || got.Coherent || got.Head.SHA != head || !got.Checks.Complete || !got.Reviews.Complete {
				t.Fatalf("discarded/rebound original evidence: %+v", got)
			}
		})
	}
	t.Run("final read unavailable", func(t *testing.T) {
		count := 0
		client := fixture(t, map[string]reply{pullPath: func(w http.ResponseWriter, _ *http.Request) {
			count++
			if count == 2 {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			encode(t, w, pr(head))
		}})
		got, err := client.Observe(t.Context(), subject)
		checkError(t, err, scm.Unavailable)
		if count != 2 || got.Coherent || !got.Checks.Complete || got.Head.SHA != head {
			t.Fatalf("lost original observation: %+v", got)
		}
	})
	t.Run("deleted fork", func(t *testing.T) {
		value := pr(head)
		value["head"].(map[string]any)["repo"] = nil
		forbidden := func(http.ResponseWriter, *http.Request) { t.Error("attempted lookup in deleted fork") }
		client := fixture(t, map[string]reply{
			pullPath: response(t, value),
			"/api/v3/repos/fork/project/commits/" + head + "/check-runs": forbidden,
		})
		got, err := client.Observe(t.Context(), subject)
		if err != nil || !got.Coherent || got.Head.SHA != head || got.Head.Repository != nil ||
			!got.Checks.Complete || !got.Statuses.Complete || !got.Reviews.Complete ||
			got.CommitEvidenceRepository.ID != 21 {
			t.Fatalf("incorrect missing fork observation: %+v", got)
		}
	})
}

func TestInvalidMetadata(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(map[string]any, *http.Request)
		kind   scm.ErrorKind
	}{
		{"missing id", func(v map[string]any, _ *http.Request) { delete(v, "id") }, scm.Protocol},
		{"missing base", func(v map[string]any, _ *http.Request) { delete(v, "base") }, scm.Protocol},
		{"malformed revision", func(v map[string]any, _ *http.Request) { v["head"].(map[string]any)["sha"] = "refs/heads/change" }, scm.Protocol},
		{"malformed repo", func(v map[string]any, _ *http.Request) {
			v["head"].(map[string]any)["repo"].(map[string]any)["full_name"] = "other/../../repos"
		}, scm.Protocol},
		{"malformed merge sha", func(v map[string]any, _ *http.Request) { v["merge_commit_sha"] = "abc" }, scm.Protocol},
		{"wrong PR", func(v map[string]any, _ *http.Request) { v["number"] = 9 }, scm.Incoherent},
		{"wrong repository", func(v map[string]any, _ *http.Request) {
			v["base"].(map[string]any)["repo"].(map[string]any)["full_name"] = "upstream/other"
		}, scm.Incoherent},
		{"wrong PR URL", func(v map[string]any, r *http.Request) { v["url"] = "http://" + r.Host + pullPath + "9" }, scm.Incoherent},
		{"contradictory fork ID", func(v map[string]any, _ *http.Request) {
			v["head"].(map[string]any)["repo"].(map[string]any)["id"] = 21
		}, scm.Incoherent},
		{"contradictory unmerged", func(v map[string]any, _ *http.Request) { v["merged_at"] = "2026-01-02T03:04:05Z" }, scm.Incoherent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := fixture(t, map[string]reply{pullPath: func(w http.ResponseWriter, r *http.Request) {
				value := pr(head)
				tt.change(value, r)
				encode(t, w, value)
			}})
			result, err := client.Observe(t.Context(), subject)
			checkError(t, err, tt.kind)
			if result.Coherent || result.ID != 0 || result.Merge != nil {
				t.Fatalf("accepted unverified PR identity: %+v", result)
			}
		})
	}
}

func TestMalformedAndUnavailableEvidence(t *testing.T) {
	for _, tt := range []struct {
		name, endpoint, body string
		kind                 scm.ErrorKind
	}{
		{"oversize", "pull", strings.Repeat("x", 4<<20+1), scm.Limit},
		{"trailing JSON", "pull", `{}{}`, scm.Protocol},
		{"null", "pull", " null ", scm.Protocol},
		{"unexpected type", "pull", `[]`, scm.Protocol},
		{"null reviews", "reviews", "null", scm.Protocol},
		{"malformed reviews", "reviews", `[{"id":1,"commit_id":"HEAD"}]`, scm.Protocol},
		{"unbound review link", "reviews", `[{"id":1,"_links":{"pull_request":{"href":"https://outside.invalid/pull/8"}}}]`, scm.Incoherent},
		{"malformed issue comment", "issue", `[null]`, scm.Protocol},
		{"unbound issue comment", "issue", `[{"id":1,"issue_url":"https://outside.invalid/issue/8"}]`, scm.Incoherent},
		{"malformed inline comment", "inline", `[{"id":1,"original_commit_id":"HEAD"}]`, scm.Protocol},
		{"unbound inline comment", "inline", `[{"id":1,"pull_request_url":"https://outside.invalid/pull/8"}]`, scm.Incoherent},
		{"missing check list", "check", `{"total_count":0}`, scm.Protocol},
		{"invalid check", "check", `{"total_count":1,"check_runs":[{}]}`, scm.Protocol},
		{"old check", "check", `{"total_count":1,"check_runs":[{"id":1,"name":"CI","head_sha":"` + old + `"}]}`, scm.Incoherent},
		{"missing status list", "status", `{"sha":"` + head + `","total_count":0}`, scm.Protocol},
		{"old status", "status", `{"sha":"` + old + `","total_count":0,"statuses":[]}`, scm.Incoherent},
		{"foreign status repository", "status", `{"sha":"` + head + `","total_count":0,"statuses":[],"repository":{"id":99,"full_name":"fork/project"}}`, scm.Incoherent},
		{"empty success", "status", `{"sha":"` + head + `","total_count":0,"state":"success","statuses":[]}`, scm.Incoherent},
		{"invalid status", "status", `{"sha":"` + head + `","total_count":1,"statuses":[{}]}`, scm.Protocol},
		{"unbound status URL", "status", `{"sha":"` + head + `","total_count":1,"statuses":[{"id":1,"context":"ci","url":"https://outside.invalid/statuses/` + head + `"}]}`, scm.Incoherent},
		{"duplicate status contexts", "status", `{"sha":"` + head + `","total_count":2,"statuses":[{"id":1,"context":"ci"},{"id":2,"context":"CI"}]}`, scm.Incoherent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			paths := map[string]string{"pull": pullPath, "reviews": reviewsPath, "issue": commentsPath, "inline": inlinePath, "check": checkPath, "status": statusPath}
			client := fixture(t, map[string]reply{paths[tt.endpoint]: func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, tt.body)
			}})
			result, err := client.Observe(t.Context(), subject)
			checkError(t, err, tt.kind)
			if result.Coherent || result.StatusState != nil || result.Statuses.Complete {
				t.Fatalf("promoted partial response: %+v", result)
			}
		})
	}
}

func TestPaginationTrustAndBounds(t *testing.T) {
	for _, tt := range []struct {
		name, link string
		kind       scm.ErrorKind
		pages      int
	}{
		{"numeric canonical", "</api/v3/repositories/21/pulls/8/reviews?page=2&per_page=100>; rel=\"next\"", "", 2},
		{"relative query", "<?per_page=100&page=2>; rel=\"next\"", "", 2},
		{"alternate host", "<https://outside.invalid" + reviewsPath + "?page=2&per_page=100>; rel=\"next\"", scm.Protocol, 1},
		{"alternate protocol", "<file://localhost" + reviewsPath + "?page=2&per_page=100>; rel=\"next\"", scm.Protocol, 1},
		{"other PR", "<" + reviewsPath + "9?page=2&per_page=100>; rel=\"next\"", scm.Protocol, 1},
		{"other repo", "</api/v3/repositories/99/pulls/8/reviews?page=2&per_page=100>; rel=\"next\"", scm.Protocol, 1},
		{"altered query", "<" + reviewsPath + "?page=2&per_page=100&filter=evil>; rel=\"next\"", scm.Protocol, 1},
		{"cycle", "<" + reviewsPath + "?page=1&per_page=100>; rel=\"next\"", scm.Protocol, 1},
		{"skipped page", "<" + reviewsPath + "?page=3&per_page=100>; rel=\"next\"", scm.Protocol, 1},
		{"duplicate next", "<?page=2&per_page=100>; rel=\"next\", <?page=2&per_page=100>; rel=\"next\"", scm.Protocol, 1},
		{"terminal last", `<?page=1>; rel="first", <?page=1>; rel="last"`, "", 1},
		{"future last without next", `<?page=2>; rel="last"`, scm.Protocol, 1},
		{"current last with next", `<?page=1>; rel="last", <?page=2&per_page=100>; rel="next"`, scm.Protocol, 1},
		{"malformed last URL", `<http://%ZZ?page=1>; rel="last"`, scm.Protocol, 1},
		{"invalid last page", `<?page=unknown>; rel="last"`, scm.Protocol, 1},
		{"ambiguous last page", `<?page=1&page=2>; rel="last"`, scm.Protocol, 1},
		{"duplicate last", `<?page=1>; rel="last", <?page=1>; rel="last"`, scm.Protocol, 1},
		{"untrusted last", `<https://outside.invalid` + reviewsPath + `?page=1>; rel="last"`, scm.Protocol, 1},
		{"invalid link", "garbage secret-token", scm.Protocol, 1},
		{"nonnumeric query", "<?page=2&per_page=%A>; rel=\"next\"", scm.Protocol, 1},
		{"page bound", "", scm.Limit, 10},
	} {
		t.Run(tt.name, func(t *testing.T) {
			count := 0
			client := fixture(t, map[string]reply{reviewsPath: func(w http.ResponseWriter, r *http.Request) {
				count++
				if r.URL.Query().Get("page") != strconv.Itoa(count) || r.URL.Query().Get("per_page") != "100" {
					t.Errorf("unexpected page request: %s", r.URL.RequestURI())
				}
				if tt.name == "page bound" {
					w.Header().Set("Link", fmt.Sprintf("<?page=%d&per_page=100>; rel=\"next\"", count+1))
				} else if count == 1 {
					w.Header().Set("Link", tt.link)
				}
				encode(t, w, []any{map[string]any{"id": count, "state": "PENDING"}})
			}})
			got, err := client.Observe(t.Context(), subject)
			if tt.kind != "" {
				checkError(t, err, tt.kind)
				if strings.Contains(err.Error(), "secret-token") {
					t.Fatal("pagination error echoed provider text")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if count != tt.pages || len(got.Reviews.Items) != count || got.Reviews.Complete != (tt.kind == "") {
				t.Fatalf("incorrect pagination result: count=%d %+v", count, got.Reviews)
			}
		})
	}
}

func TestCombinedStatusParentCommitURL(t *testing.T) {
	for _, tt := range []struct {
		name, host, path string
		wantError        bool
	}{
		{"absent", "", "", false},
		{"commit API route", "", "/api/v3/repos/upstream/project/commits/" + head, false},
		{"documented API route", "", "/api/v3/repos/upstream/project/" + head, false},
		{"numeric repository API route", "", "/api/v3/repositories/21/commits/" + head, false},
		{"different commit", "", "/api/v3/repos/upstream/project/commits/" + old, true},
		{"fork repository", "", "/api/v3/repos/fork/project/" + head, true},
		{"untrusted origin", "outside.invalid", "/api/v3/repos/upstream/project/commits/" + head, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := fixture(t, map[string]reply{statusPath: func(w http.ResponseWriter, r *http.Request) {
				body := map[string]any{
					"sha": head, "state": "success", "total_count": 1,
					"statuses": []any{map[string]any{"id": 1, "context": "ci", "state": "success"}},
				}
				if tt.path != "" {
					host := r.Host
					if tt.host != "" {
						host = tt.host
					}
					body["commit_url"] = "http://" + host + tt.path
				}
				encode(t, w, body)
			}})
			got, err := client.Observe(t.Context(), subject)
			if tt.wantError {
				checkError(t, err, scm.Incoherent)
				if got.Statuses.Complete || got.Coherent || got.StatusState != nil {
					t.Fatalf("conflicting status parent promoted: %+v", got)
				}
				return
			}
			if err != nil || !got.Coherent || !got.Statuses.Complete || len(got.Statuses.Items) != 1 ||
				got.StatusState == nil || *got.StatusState != "success" {
				t.Fatalf("valid status parent rejected: %+v, %v", got, err)
			}
		})
	}
}

func TestCountedPagination(t *testing.T) {
	for _, tt := range []struct {
		name                    string
		endpoint                string
		firstCount, secondCount int
		firstLink, secondLink   bool
		duplicate               bool
		kind                    scm.ErrorKind
	}{
		{"checks", checkPath, 2, 2, true, false, false, ""},
		{"statuses", statusPath, 2, 2, true, false, false, ""},
		{"missing next", checkPath, 2, 2, false, false, false, scm.Incoherent},
		{"extra next", checkPath, 1, 1, true, false, false, scm.Incoherent},
		{"changed count", checkPath, 2, 3, true, false, false, scm.Incoherent},
		{"duplicate records", checkPath, 2, 2, true, false, true, scm.Incoherent},
		{"excess records", checkPath, 0, 0, false, false, false, scm.Incoherent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := fixture(t, map[string]reply{tt.endpoint: func(w http.ResponseWriter, r *http.Request) {
				number, _ := strconv.Atoi(r.URL.Query().Get("page"))
				count, next, id := tt.firstCount, tt.firstLink, number
				if number > 1 {
					count, next = tt.secondCount, tt.secondLink
				}
				if tt.duplicate {
					id = 1
				}
				q := r.URL.Query()
				q.Set("page", strconv.Itoa(number+1))
				if next {
					w.Header().Set("Link", "<?"+q.Encode()+">; rel=\"next\", <?page=2>; rel=\"last\"")
				}
				if tt.endpoint == checkPath {
					run := map[string]any{"id": id, "name": "CI", "head_sha": head, "status": "in_progress", "conclusion": nil,
						"url": "http://" + r.Host + "/api/v3/repos/Upstream/Project/check-runs/" + strconv.Itoa(id),
						"app": map[string]any{"id": 73}, "check_suite": map[string]any{"id": 49}}
					encode(t, w, map[string]any{"total_count": count, "check_runs": []any{run}})
				} else {
					status := map[string]any{"id": id, "context": "ci" + strconv.Itoa(id), "state": "pending",
						"url": "http://" + r.Host + "/api/v3/repos/upstream/project/statuses/" + head}
					encode(t, w, map[string]any{"sha": head, "state": "pending", "total_count": count, "statuses": []any{status},
						"repository": map[string]any{"id": 21, "full_name": "Upstream/Project"}})
				}
			}})
			got, err := client.Observe(t.Context(), subject)
			if tt.kind != "" {
				checkError(t, err, tt.kind)
				if got.Checks.Complete || got.Coherent {
					t.Fatalf("accepted incomplete checks: %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.endpoint == checkPath {
				if !got.Checks.Complete || len(got.Checks.Items) != 2 || got.Checks.Items[0].Conclusion != nil ||
					got.Checks.Items[0].AppID == nil || *got.Checks.Items[0].AppID != 73 ||
					got.Checks.Items[1].SuiteID == nil || *got.Checks.Items[1].SuiteID != 49 {
					t.Fatalf("incorrect checks: %+v", got.Checks)
				}
			} else if !got.Statuses.Complete || len(got.Statuses.Items) != 2 || got.StatusState == nil || *got.StatusState != "pending" {
				t.Fatalf("incorrect statuses: %+v", got.Statuses)
			}
		})
	}
}

func TestInputAndTransport(t *testing.T) {
	for _, endpoint := range []string{
		"http://outside.invalid", "https://who:secret-token@outside.invalid", "https://outside.invalid?secret-token",
		"https://outside.invalid/api/../private", "https://outside.invalid/#", "https://outside.invalid/%2e%2e", "%", "https://",
	} {
		_, err := github.New(endpoint, nil)
		checkError(t, err, scm.InvalidInput)
		if strings.Contains(err.Error(), "secret-token") {
			t.Fatal("endpoint error echoed credentials")
		}
	}
	if _, err := github.New("https://outside.invalid/api/v3/", nil); err != nil {
		t.Fatal(err)
	}

	client := fixture(t, nil)
	bad := subject
	bad.Repository.Name = ".."
	_, err := client.Observe(t.Context(), bad)
	checkError(t, err, scm.InvalidInput)

	bad = subject
	bad.Repository.ID = 90
	_, err = client.Observe(t.Context(), bad)
	checkError(t, err, scm.Incoherent)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = client.Observe(ctx, subject)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled call returned %v", err)
	}

	transport := fixture(t, map[string]reply{pullPath: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = fmt.Fprint(w, `{"id":1}`)
	}})
	_, err = transport.Observe(t.Context(), subject)
	checkError(t, err, scm.Transport)

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") }))
	client, err = github.New(server.URL, func() string { return "secret-token\nAuthorization: invalid" })
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Observe(t.Context(), subject)
	checkError(t, err, scm.InvalidInput)
	if strings.Contains(err.Error(), "secret-token") {
		t.Fatal("credential error echoed the token")
	}
	client, err = github.New(server.URL, func() string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	_, err = client.Observe(t.Context(), subject)
	checkError(t, err, scm.Transport)
}

func TestInFlightCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := fixture(t, map[string]reply{reviewsPath: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = fmt.Fprint(w, "[")
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		cancel()
		<-r.Context().Done()
	}})
	got, err := client.Observe(ctx, subject)
	if !errors.Is(err, context.Canceled) || got.Reviews.Complete || got.Coherent || got.Head.SHA != head {
		t.Fatalf("cancellation lost or promoted partial data: %+v, %v", got, err)
	}
}

func TestRedirectDoesNotSendCredentials(t *testing.T) {
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("adapter followed untrusted redirect (authorization present: %t)", r.Header.Get("Authorization") != "")
	}))
	defer sink.Close()
	for _, location := range []string{sink.URL + "/capture", "http://127.0.0.1/%", pullPath + "?page=2"} {
		t.Run(location, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != pullPath {
					t.Error("adapter followed same-host redirect")
				}
				w.Header().Set("Location", location)
				w.WriteHeader(http.StatusTemporaryRedirect)
			}))
			defer server.Close()
			client, err := github.New(server.URL+"/api/v3", func() string { return "secret-token" })
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Observe(t.Context(), subject)
			f := checkError(t, err, scm.Protocol)
			if f.HTTPStatus != http.StatusTemporaryRedirect {
				t.Fatalf("redirect status missing: %+v", f)
			}
		})
	}
}

func TestSecondaryRateLimit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		err := json.NewEncoder(w).Encode(map[string]string{"message": "You have exceeded a secondary rate limit (secret token)"})
		if err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	client, err := github.New(server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Observe(t.Context(), subject)
	f := checkError(t, err, scm.RateLimited)
	if f.RetryAt != nil || strings.Contains(err.Error(), "secret token") {
		t.Fatalf("invalid retry/redaction metadata: %+v", f)
	}
}

func TestAggregateStatusConsistency(t *testing.T) {
	for _, tt := range []struct {
		name     string
		reported any
		states   []string
		kind     scm.ErrorKind
	}{
		{"failures dominate running checks", "failure", []string{"pending", "error"}, ""},
		{"incomplete cannot be success", "success", []string{"pending"}, scm.Incoherent},
		{"explicit failure cannot be success", "success", []string{"failure"}, scm.Incoherent},
		{"empty cannot fail", "failure", nil, scm.Incoherent},
		{"all contexts successful", "success", []string{"success"}, ""},
		{"all success cannot fail", "failure", []string{"success"}, scm.Incoherent},
		{"unknown component cannot certify success", "success", []string{"unrecognized"}, scm.Incoherent},
		{"unknown context state", "pending", []string{"unrecognized"}, ""},
		{"unknown aggregate state", "unrecognized", []string{"unrecognized"}, ""},
		{"null aggregate state", nil, []string{"success"}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			statuses := make([]any, 0, len(tt.states))
			for i, state := range tt.states {
				statuses = append(statuses, map[string]any{"id": i + 1, "context": strconv.Itoa(i + 1), "state": state})
			}
			client := fixture(t, map[string]reply{statusPath: response(t, map[string]any{
				"sha": head, "state": tt.reported, "total_count": len(statuses), "statuses": statuses,
			})})
			got, err := client.Observe(t.Context(), subject)
			if tt.kind != "" {
				checkError(t, err, tt.kind)
				if got.StatusState != nil || got.Statuses.Complete || len(got.Statuses.Items) != len(tt.states) {
					t.Fatalf("contradictory status promoted or evidence lost: %+v", got)
				}
				return
			}
			if err != nil || !got.Statuses.Complete || (tt.reported == nil && got.StatusState != nil) ||
				(tt.reported != nil && (got.StatusState == nil || *got.StatusState != tt.reported)) {
				t.Fatalf("provider status not preserved: %+v, %v", got, err)
			}
		})
	}
}

func TestProviderPageSizeViolation(t *testing.T) {
	reviews := make([]any, 101)
	for i := range reviews {
		reviews[i] = map[string]any{"id": i + 1, "state": "COMMENTED"}
	}
	client := fixture(t, map[string]reply{reviewsPath: response(t, reviews)})
	got, err := client.Observe(t.Context(), subject)
	checkError(t, err, scm.Protocol)
	if got.Reviews.Complete || len(got.Reviews.Items) != 0 {
		t.Fatalf("oversize page was accepted: %+v", got.Reviews)
	}
}

func TestEndpointPartialErrors(t *testing.T) {
	for _, p := range []string{reviewsPath, commentsPath, inlinePath, checkPath, statusPath} {
		t.Run(p, func(t *testing.T) {
			client := fixture(t, map[string]reply{p: func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNotFound)
			}})
			got, err := client.Observe(t.Context(), subject)
			checkError(t, err, scm.Unavailable)
			if got.Coherent || got.Statuses.Complete || got.Head.SHA != head {
				t.Fatalf("wrong partial observation: %+v", got)
			}
			if p == statusPath && (!got.Checks.Complete || !got.Reviews.Complete || !got.InlineComments.Complete) {
				t.Fatalf("earlier evidence discarded: %+v", got)
			}
		})
	}
}

func TestSecondaryRateLimitBodyCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := fixture(t, map[string]reply{pullPath: func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"message":"`)
		if err := http.NewResponseController(w).Flush(); err != nil {
			t.Error(err)
		}
		cancel()
		<-r.Context().Done()
	}})
	_, err := client.Observe(ctx, subject)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation hidden by HTTP permission error: %v", err)
	}
}

func TestCombinedStatusChangesBetweenPages(t *testing.T) {
	client := fixture(t, map[string]reply{statusPath: func(w http.ResponseWriter, r *http.Request) {
		first := r.URL.Query().Get("page") == "1"
		state, id, contextName := "failure", 2, "new"
		if first {
			state, id, contextName = "pending", 1, "old"
			w.Header().Set("Link", `<?page=2&per_page=100>; rel="next"`)
		}
		encode(t, w, map[string]any{"sha": head, "state": state, "total_count": 2,
			"statuses": []any{map[string]any{"id": id, "context": contextName, "state": state}}})
	}})
	got, err := client.Observe(t.Context(), subject)
	checkError(t, err, scm.Incoherent)
	if got.Coherent || got.Statuses.Complete || got.StatusState != nil ||
		len(got.Statuses.Items) != 1 || got.Statuses.Items[0].Context != "old" {
		t.Fatalf("inconsistent status pagination: %+v", got)
	}
}

func TestTruncatedForbiddenResponse(t *testing.T) {
	client := fixture(t, map[string]reply{pullPath: func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprint(w, `{"message":"partial`)
	}})
	_, err := client.Observe(t.Context(), subject)
	checkError(t, err, scm.Transport)
}

func TestObservationResponseBudget(t *testing.T) {
	const limit = 4 << 20
	padding := strings.Repeat(" ", limit)
	requests := 0
	client := fixture(t, map[string]reply{reviewsPath: func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Length", strconv.Itoa(limit))
		w.Header().Set("Link", fmt.Sprintf("<?page=%d&per_page=100>; rel=\"next\"", requests+1))
		prefix := fmt.Sprintf(`[{"id":%d,"state":"COMMENTED"}]`, requests)
		_, _ = fmt.Fprint(w, prefix, padding[:limit-len(prefix)])
	}})
	got, err := client.Observe(t.Context(), subject)
	checkError(t, err, scm.Limit)
	if got.Reviews.Complete || got.Coherent || len(got.Reviews.Items) != 7 || requests != 8 {
		t.Fatalf("observation budget not enforced: requests=%d reviews=%+v", requests, got.Reviews)
	}
}
