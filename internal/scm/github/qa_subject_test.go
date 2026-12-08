package github

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/scm"
)

func TestQAOpenPullPinsUpstreamAndFork(t *testing.T) {
	repo := scm.Repository{Owner: "fixture", Name: "qa", ID: 7}
	for _, scenario := range []string{"invalid number", "wrong actor", "wrong upstream", "unavailable", "closed", "merge metadata", "missing fork", "invalid branch", "open nondraft"} {
		t.Run(scenario, func(t *testing.T) {
			sha := strings.Repeat("a", 40)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Errorf("unexpected SCM write: %s", r.Method)
					w.WriteHeader(405)
					return
				}
				switch r.URL.Path {
				case "/user":
					if scenario == "wrong actor" {
						fmt.Fprint(w, "{\"id\":21}")
						return
					}
					fmt.Fprint(w, "{\"id\":22}")
				case "/repos/fixture/qa":
					if scenario == "wrong upstream" {
						fmt.Fprint(w, "{\"id\":17,\"full_name\":\"fixture/qa\"}")
						return
					}
					fmt.Fprint(w, "{\"id\":7,\"full_name\":\"fixture/qa\"}")
				case "/repos/fixture/qa/pulls/3":
					if scenario == "unavailable" {
						w.WriteHeader(404)
						return
					}
					state, branch, merge := "open", "candidate", ""
					fork := "{\"id\":8,\"full_name\":\"contributor/qa\"}"
					if scenario == "closed" {
						state = "closed"
					}
					if scenario == "invalid branch" {
						branch = "bad..ref"
					}
					if scenario == "missing fork" {
						fork = "null"
					}
					if scenario == "merge metadata" {
						merge = ",\"merged_at\":\"2026-07-01T01:00:00Z\""
					}
					fmt.Fprintf(w, "{\"id\":50,\"number\":3,\"state\":%q,\"draft\":false,\"merged\":false,\"head\":{\"ref\":%q,\"sha\":%q,\"repo\":%s},\"base\":{\"ref\":\"release\",\"sha\":%q,\"repo\":{\"id\":7,\"full_name\":\"fixture/qa\"}}%s}", state, branch, sha, fork, sha, merge)
				default:
					t.Errorf("unnecessary endpoint: %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			adapter, err := NewPublisher(server.URL, 22, func() string { return "fixture-token" })
			if err != nil {
				t.Fatal(err)
			}
			input := scm.PullRequest{Repository: repo, Number: 3}
			if scenario == "invalid number" {
				input.Number = 0
			}
			seen, err := adapter.OpenPull(t.Context(), input)
			if err != nil && scenario == "open nondraft" || err == nil && scenario != "open nondraft" {
				t.Fatalf("unexpected observation: %+v, %v", seen, err)
			}
			if err == nil && (seen.PullRequest != input || seen.ID != 50 || seen.Head.Repository.ID != 8 || seen.Head.SHA != sha ||
				seen.Base.Repository.ID != repo.ID || seen.Base.Ref != "release" || seen.Draft == nil || *seen.Draft) {
				t.Fatalf("incomplete exact subject: %+v", seen)
			}
		})
	}
}

func TestQAPublicationPreflightsExactSubjectAndPeer(t *testing.T) {
	for _, scenario := range []string{"eligible", "self", "unknown", "base changed", "head changed", "closed", "actor mismatch", "upstream mismatch", "report with unknown author"} {
		t.Run(scenario, func(t *testing.T) {
			intent := publicationIntent(scm.PublishReview)
			intent.QA, intent.Review = true, scm.Approve
			intent.Base = scm.PublicationRevision{Repository: intent.Pull.Repository, Branch: "main", SHA: strings.Repeat("b", 40)}
			if scenario == "report with unknown author" {
				intent.Kind, intent.Review = scm.PublishReport, ""
			}
			_, provider := pubServer(t, func(origin string, w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("preflight performed a write: %s", r.Method)
					w.WriteHeader(405)
					return
				}
				switch r.URL.Path {
				case pubPrefix + "/user":
					id := 17
					if scenario == "actor mismatch" {
						id = 18
					}
					putPublicationJSON(t, w, http.StatusOK, map[string]any{"id": id})
				case pubRepo:
					repository := intent.Pull.Repository
					if scenario == "upstream mismatch" {
						repository.ID++
					}
					putPublicationJSON(t, w, http.StatusOK, wireRepository(repository))
				case pubPull:
					facts := pubMetadata(intent, origin)
					facts["user"] = map[string]any{"id": 18}
					switch scenario {
					case "self":
						facts["user"] = map[string]any{"id": 17}
					case "unknown", "report with unknown author":
						delete(facts, "user")
					case "base changed":
						facts["base"].(map[string]any)["sha"] = strings.Repeat("c", 40)
					case "head changed":
						facts["head"].(map[string]any)["sha"] = strings.Repeat("c", 40)
					case "closed":
						facts["state"] = "closed"
					}
					putPublicationJSON(t, w, http.StatusOK, facts)
				default:
					t.Errorf("unexpected route: %s", r.URL.Path)
					w.WriteHeader(404)
				}
			})
			send, err := provider.PreparePublication(t.Context(), intent, publishMarker)
			switch scenario {
			case "eligible", "report with unknown author":
				if err != nil || send == nil {
					t.Fatalf("exact eligible QA intent did not yield a publication dispatch: %v", err)
				}
			case "self", "unknown", "actor mismatch":
				requirePublicationError(t, err, scm.Permission)
			default:
				requirePublicationError(t, err, scm.Incoherent)
			}
		})
	}
}
