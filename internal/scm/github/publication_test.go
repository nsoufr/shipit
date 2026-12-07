package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
)

const (
	publishMarker = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"
	pubPrefix     = "/api/v3"
	pubRepo       = pubPrefix + "/repos/owner/repo"
	pubPull       = pubRepo + "/pulls/7"
	pubIssue      = pubRepo + "/issues/7"
)

func publicationIntent(kind scm.PublicationKind) scm.Publication {
	repo := scm.Repository{ID: 6, Owner: "owner", Name: "repo"}
	p := scm.Publication{
		ID: "publish-1", Project: project.ID(strings.Repeat("a", 64)), Kind: kind,
		Pull: scm.PullRequest{Repository: repo, Number: 7}, PullID: 73,
		Head: scm.PublicationRevision{Repository: repo, Branch: "feature/nested", SHA: strings.Repeat("a", 40)},
		Body: "full fixture payload",
	}
	switch kind {
	case scm.PublishDraft:
		p.Pull.Number, p.PullID = 0, 0
		p.Base = scm.PublicationRevision{Repository: repo, Branch: "main", SHA: strings.Repeat("b", 40)}
		p.Title = "Fixture draft"
	case scm.PublishReview:
		p.Review = scm.ReviewComment
	}
	return p
}

func requirePublicationError(t *testing.T, err error, want scm.ErrorKind) *scm.Error {
	t.Helper()
	var got *scm.Error
	if !errors.As(err, &got) || got.Kind != want {
		t.Fatalf("error %v, want %s", err, want)
	}
	return got
}

func putPublicationJSON(t *testing.T, w http.ResponseWriter, status int, v any) {
	t.Helper()
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		t.Error(err)
	}
}

func pubServer(t *testing.T, handle func(string, http.ResponseWriter, *http.Request)) (string, *Publisher) {
	t.Helper()
	origins := make(chan string, 1)
	var once sync.Once
	var origin string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { origin = <-origins })
		if r.Header.Get("Authorization") != "Bearer private-fixture" ||
			r.Header.Get("X-GitHub-Api-Version") != apiVersion || r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("publication request lacks verified transport headers: %s", r.URL.Path)
		}
		handle(origin, w, r)
	}))
	t.Cleanup(server.Close)
	origins <- server.URL
	publisher, err := NewPublisher(server.URL+pubPrefix, 17, func() string { return "private-fixture" })
	if err != nil {
		t.Fatal(err)
	}
	return server.URL, publisher
}

func wireRepository(r scm.Repository) map[string]any {
	return map[string]any{"id": r.ID, "full_name": strings.ToUpper(r.Owner) + "/" + r.Name}
}

func wireRevision(r scm.PublicationRevision) map[string]any {
	return map[string]any{"repo": wireRepository(r.Repository), "sha": r.SHA, "ref": r.Branch}
}

func pubMetadata(p scm.Publication, origin string) map[string]any {
	base := p.Base
	if base.Repository.ID == 0 {
		base = scm.PublicationRevision{Repository: p.Pull.Repository, Branch: "main", SHA: strings.Repeat("b", 40)}
	}
	return map[string]any{
		"id": 73, "number": 7, "user": map[string]any{"id": 17}, "title": p.Title,
		"draft": true, "state": "open", "url": origin + pubPull,
		"head": wireRevision(p.Head), "base": wireRevision(base),
	}
}

func parsePublicationRequest[T any](t *testing.T, r *http.Request) T {
	t.Helper()
	var v T
	if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Idempotency-Key") != "" {
		t.Error("missing JSON content type or unexpected idempotency header")
	}
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		t.Error(err)
	}
	return v
}

func TestDraftPublicationExactForkAndBranchReceipt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fork     scm.Repository
		head     string
		headRepo string
	}{
		{"same repository", scm.Repository{}, "feature/nested", ""},
		{"fork", scm.Repository{ID: 16, Owner: "fork", Name: "repo"}, "fork:feature/nested", ""},
		{"same owner fork", scm.Repository{ID: 16, Owner: "owner", Name: "fork"}, "owner:feature/nested", "fork"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := publicationIntent(scm.PublishDraft)
			if tc.fork.ID != 0 {
				p.Head.Repository = tc.fork
			}
			headPath := pubPrefix + "/repos/" + p.Head.Repository.Owner + "/" + p.Head.Repository.Name
			var posts atomic.Int32
			origin, adapter := pubServer(t, func(origin string, w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == pubRepo+"/pulls" {
					posts.Add(1)
					input := parsePublicationRequest[draftRequest](t, r)
					if !input.Draft || input.MaintainerCanModify || input.Head != tc.head || input.HeadRepo != tc.headRepo || input.Base != p.Base.Branch ||
						input.Title != p.Title || input.Body != "<!-- Shipit publication "+publishMarker+" -->\n\n"+p.Body {
						t.Errorf("incorrect draft payload: %+v", input)
					}
					result := pubMetadata(p, origin)
					result["body"] = input.Body
					putPublicationJSON(t, w, http.StatusCreated, result)
					return
				}
				switch r.URL.Path {
				case pubPrefix + "/user":
					putPublicationJSON(t, w, 200, map[string]int{"id": 17})
				case pubRepo:
					putPublicationJSON(t, w, 200, wireRepository(p.Base.Repository))
				case pubRepo + "/git/ref/heads/" + p.Base.Branch:
					putPublicationJSON(t, w, 200, gitRef(p.Base))
				case headPath + "/git/ref/heads/" + p.Head.Branch:
					putPublicationJSON(t, w, 200, gitRef(p.Head))
				case headPath:
					putPublicationJSON(t, w, 200, wireRepository(p.Head.Repository))
				default:
					t.Errorf("unexpected draft request: %s %s", r.Method, r.URL)
					w.WriteHeader(404)
				}
			})
			if scope := adapter.Scope(); scope.Provider != "github" || scope.Endpoint != origin+pubPrefix || scope.AuthorID != 17 {
				t.Fatalf("unexpected scope: %+v", scope)
			}
			var calls atomic.Int32
			adapter.client.credential = func() string {
				if calls.Add(1) == 1 {
					return "private-fixture"
				}
				return "different-actor"
			}
			send, err := adapter.PreparePublication(t.Context(), p, publishMarker)
			if err != nil || posts.Load() != 0 {
				t.Fatalf("preflight wrote or failed: %v, posts=%d", err, posts.Load())
			}
			got, err := send(t.Context())
			if err != nil || got.ObjectID != 73 || got.PullID != 73 || got.Pull.Number != 7 ||
				got.Head != p.Head || got.Base != p.Base || got.AuthorID != 17 || posts.Load() != 1 || calls.Load() != 1 {
				t.Fatalf("draft response: %+v, %v, posts %d credentials %d", got, err, posts.Load(), calls.Load())
			}
		})
	}
}

func gitRef(r scm.PublicationRevision) map[string]any {
	return map[string]any{"ref": "refs/heads/" + r.Branch, "object": map[string]any{"sha": r.SHA, "type": "commit"}}
}

func TestPublicationPreflightRejectsAlteredSubjectsAndUnusableAuth(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   scm.PublicationKind
		route  string
		status int
		mutate func(map[string]any)
		want   scm.ErrorKind
	}{
		{"author mismatch", scm.PublishReport, pubPrefix + "/user", 200, func(v map[string]any) { v["id"] = 18 }, scm.Permission},
		{"unauthorized", scm.PublishReport, pubPrefix + "/user", 401, nil, scm.Authentication},
		{"hidden parent", scm.PublishReport, pubPull, 404, nil, scm.Unavailable},
		{"older head", scm.PublishReview, pubPull, 200, func(v map[string]any) { v["head"].(map[string]any)["sha"] = strings.Repeat("c", 40) }, scm.Incoherent},
		{"renamed/reused PR", scm.PublishReport, pubPull, 200, func(v map[string]any) { v["id"] = 74 }, scm.Incoherent},
		{"absent fork", scm.PublishReview, pubPull, 200, func(v map[string]any) { v["head"].(map[string]any)["repo"] = nil }, scm.Incoherent},
		{"repository moved", scm.PublishDraft, pubRepo, 200, func(v map[string]any) { v["id"] = 12 }, scm.Incoherent},
		{"missing repo fields", scm.PublishDraft, pubRepo, 200, func(v map[string]any) { delete(v, "full_name") }, scm.Protocol},
		{"branch moved", scm.PublishDraft, pubRepo + "/git/ref/heads/main", 200, func(v map[string]any) { v["object"].(map[string]any)["sha"] = strings.Repeat("c", 40) }, scm.Incoherent},
		{"branch wrong ref", scm.PublishDraft, pubRepo + "/git/ref/heads/main", 200, func(v map[string]any) { v["ref"] = "refs/heads/nearby" }, scm.Incoherent},
		{"branch malformed sha", scm.PublishDraft, pubRepo + "/git/ref/heads/main", 200, func(v map[string]any) { v["object"].(map[string]any)["sha"] = "abc" }, scm.Protocol},
		{"listing at ref", scm.PublishDraft, pubRepo + "/git/ref/heads/main", 200, func(v map[string]any) { v["extraLink"] = true }, scm.Protocol},
		{"listing at repo", scm.PublishDraft, pubRepo, 200, func(v map[string]any) { v["extraLink"] = true }, scm.Protocol},
		{"base ref inaccessible", scm.PublishDraft, pubRepo + "/git/ref/heads/main", 404, nil, scm.Unavailable},
		{"hidden fork", scm.PublishDraft, pubPrefix + "/repos/fork/repo", 404, nil, scm.Unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := publicationIntent(tc.kind)
			if tc.name == "hidden fork" {
				p.Head.Repository = scm.Repository{ID: 9, Owner: "fork", Name: "repo"}
			}
			_, adapter := pubServer(t, func(origin string, w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected write %s %s", r.Method, r.URL)
				}
				var result map[string]any
				switch r.URL.Path {
				case pubPrefix + "/user":
					result = map[string]any{"id": 17}
				case pubRepo:
					result = wireRepository(p.Base.Repository)
				case pubRepo + "/git/ref/heads/main":
					result = gitRef(p.Base)
				case pubPull:
					result = pubMetadata(p, origin)
				default:
					result = map[string]any{}
				}
				status := 200
				if r.URL.Path == tc.route {
					status = tc.status
					if tc.mutate != nil {
						tc.mutate(result)
					}
				}
				if result["extraLink"] == true {
					w.Header().Set("Link", "<secret>; rel=\"next\"")
				}
				putPublicationJSON(t, w, status, result)
			})
			_, err := adapter.PreparePublication(t.Context(), p, publishMarker)
			requirePublicationError(t, err, tc.want)
		})
	}
	for _, token := range []string{"", "private fixture", strings.Repeat("a", 4097)} {
		adapter, err := NewPublisher("https://api.example", 17, func() string { return token })
		if err != nil {
			t.Fatal(err)
		}
		_, err = adapter.PreparePublication(t.Context(), publicationIntent(scm.PublishReport), publishMarker)
		requirePublicationError(t, err, scm.Authentication)
	}
	for _, tc := range []struct {
		endpoint string
		author   int64
		get      func() string
	}{
		{"http://external.example", 17, func() string { return "fixture" }},
		{"https://api.example", 0, func() string { return "fixture" }},
		{"https://api.example", 17, nil},
	} {
		_, err := NewPublisher(tc.endpoint, tc.author, tc.get)
		requirePublicationError(t, err, scm.InvalidInput)
	}
	adapter, err := NewPublisher("https://api.example", 17, func() string { return "fixture" })
	if err != nil {
		t.Fatal(err)
	}
	for _, unsafe := range []string{"<script>", strings.Repeat("A", 65), strings.Repeat("A", 25), strings.Repeat("A", 25) + "1"} {
		_, err := adapter.PreparePublication(t.Context(), publicationIntent(scm.PublishReport), unsafe)
		requirePublicationError(t, err, scm.InvalidInput)
	}
	p := publicationIntent(scm.PublishReport)
	p.PullID = 0
	_, err = adapter.PreparePublication(t.Context(), p, publishMarker)
	requirePublicationError(t, err, scm.InvalidInput)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := adapter.PreparePublication(ctx, publicationIntent(scm.PublishReport), publishMarker); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestReviewPublicationUsesExplicitCommitAndDisposition(t *testing.T) {
	for _, event := range []scm.Disposition{scm.ReviewComment, scm.Approve, scm.RequestChanges} {
		t.Run(string(event), func(t *testing.T) {
			p := publicationIntent(scm.PublishReview)
			p.Review = event
			var observedAfter atomic.Bool
			_, adapter := pubServer(t, func(origin string, w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case pubPrefix + "/user":
					putPublicationJSON(t, w, 200, map[string]int{"id": 17})
				case pubPull:
					pr := p
					if observedAfter.Load() {
						pr.Head.SHA = strings.Repeat("c", 40)
					}
					putPublicationJSON(t, w, 200, pubMetadata(pr, origin))
				case pubPull + "/reviews":
					input := parsePublicationRequest[reviewRequest](t, r)
					if input.Event != event || input.SHA != p.Head.SHA || !strings.HasSuffix(input.Body, p.Body) {
						t.Errorf("review changed exact request: %+v", input)
					}
					link := map[string]any{"pull_request": map[string]any{"href": origin + pubPull}}
					result := map[string]any{
						"id": 91, "body": input.Body, "commit_id": input.SHA, "state": reviewState(event),
						"user": map[string]any{"id": 17}, "_links": link,
					}
					observedAfter.Store(true)
					putPublicationJSON(t, w, 200, result)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			})
			send, err := adapter.PreparePublication(t.Context(), p, publishMarker)
			if err != nil {
				t.Fatal(err)
			}
			result, err := send(t.Context())
			if err != nil || result.Head != p.Head || result.ObjectID != 91 || result.PullID != p.PullID ||
				result.Review != reviewState(event) || !observedAfter.Load() {
				t.Fatalf("revision move changed historical evidence: %+v, %v", result, err)
			}
		})
	}
}

func TestPublicationPOSTProtocolErrorsAreSecretSafe(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		link   string
		want   scm.ErrorKind
	}{
		{"rate limited", 429, `{"message":"private-fixture"}`, "", scm.RateLimited},
		{"malformed 201", 201, "private-fixture", "", scm.Protocol},
		{"redirect", 307, "private-fixture", "", scm.Protocol},
		{"unreachable", 503, "private-fixture", "", scm.Transport},
		{"unsupported next", 201, "{}", `<private-fixture>; rel="next"`, scm.Protocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := publicationIntent(scm.PublishReport)
			_, adapter := pubServer(t, func(origin string, w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case pubPrefix + "/user":
					putPublicationJSON(t, w, 200, map[string]int{"id": 17})
				case pubPull:
					putPublicationJSON(t, w, 200, pubMetadata(p, origin))
				case pubIssue + "/comments":
					input := parsePublicationRequest[reportRequest](t, r)
					if !strings.Contains(input.Body, "Reviewed revision: `"+p.Head.SHA+"`") {
						t.Errorf("report omitted visible exact head: %q", input.Body)
					}
					w.Header().Set("Retry-After", "15")
					w.Header().Set("Location", origin+"/private-fixture")
					if tc.link != "" {
						w.Header().Set("Link", tc.link)
					}
					w.WriteHeader(tc.status)
					fmt.Fprint(w, tc.body)
				default:
					t.Errorf("would have followed an untrusted redirect to %s", r.URL.Path)
					w.WriteHeader(404)
				}
			})
			send, err := adapter.PreparePublication(t.Context(), p, publishMarker)
			if err != nil {
				t.Fatal(err)
			}
			got, err := send(t.Context())
			typed := requirePublicationError(t, err, tc.want)
			if strings.Contains(err.Error(), "private-fixture") || got.ObjectID != 0 ||
				(tc.status == 429 && (typed.HTTPStatus != 429 || typed.RetryAt == nil)) {
				t.Fatalf("invalid partial report: %+v, %+v", got, typed)
			}
		})
	}
}
