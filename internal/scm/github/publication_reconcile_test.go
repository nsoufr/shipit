package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/scm"
)

func correlatedBody(p scm.Publication) string {
	body := "<!-- Shipit publication " + publishMarker + " -->\n\n"
	if p.Kind == scm.PublishReport {
		body += "Reviewed revision: `" + p.Head.SHA + "`\n\n"
	}
	return body + p.Body
}

func TestDiscussionReconciliationRequiresUniqueExactEvidence(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind scm.PublicationKind
		want scm.ErrorKind
		id   int64
	}{
		{"report on older SHA", scm.PublishReport, "", 81},
		{"review on older SHA", scm.PublishReview, "", 81},
		{"unreadable reports", scm.PublishReport, scm.Permission, 0},
		{"expired credential", scm.PublishReport, scm.Authentication, 0},
		{"unreadable reviews", scm.PublishReview, scm.Permission, 0},
		{"mismatched parent", scm.PublishReport, scm.Incoherent, 0},
		{"marker forged by other actor", scm.PublishReport, scm.Unavailable, 0},
		{"marker from unknown actor", scm.PublishReport, scm.Incoherent, 81},
		{"edited report", scm.PublishReport, scm.Incoherent, 81},
		{"wrong review commit", scm.PublishReview, scm.Incoherent, 81},
		{"dismissed review", scm.PublishReview, scm.Incoherent, 81},
		{"credential echoed in review state", scm.PublishReview, scm.Incoherent, 81},
		{"invalid review commit", scm.PublishReview, scm.Protocol, 0},
		{"no report", scm.PublishReport, scm.Unavailable, 0},
		{"pagination is partial", scm.PublishReport, scm.Protocol, 0},
		{"duplicate marker across pages", scm.PublishReport, scm.Incoherent, 0},
		{"same PR not confirmed afterward", scm.PublishReport, scm.Incoherent, 81},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := publicationIntent(tc.kind)
			parentReads := 0
			listPath := pubIssue + "/comments"
			if p.Kind == scm.PublishReview {
				listPath = pubPull + "/reviews"
			}
			_, adapter := pubServer(t, func(origin string, w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("reconciliation wrote via %s", r.Method)
				}
				switch r.URL.Path {
				case pubPrefix + "/user":
					if tc.name == "expired credential" {
						w.WriteHeader(401)
						return
					}
					putPublicationJSON(t, w, 200, map[string]int{"id": 17})
				case pubPull:
					pr := p
					pr.Head.SHA = strings.Repeat("c", 40)
					result := pubMetadata(pr, origin)
					parentReads++
					if tc.name == "mismatched parent" || (tc.name == "same PR not confirmed afterward" && parentReads == 2) {
						result["id"] = 99
					}
					putPublicationJSON(t, w, 200, result)
				case listPath:
					comment := map[string]any{"id": 81, "body": correlatedBody(p), "user": map[string]int{"id": 17}}
					if p.Kind == scm.PublishReview {
						comment["pull_request_url"] = origin + pubPull
						comment["commit_id"] = p.Head.SHA
						comment["state"] = "COMMENTED"
					} else {
						comment["issue_url"] = origin + pubIssue
					}
					switch tc.name {
					case "unreadable reports", "unreadable reviews":
						putPublicationJSON(t, w, 403, map[string]any{})
						return
					case "marker forged by other actor":
						comment["user"] = map[string]int{"id": 99}
					case "marker from unknown actor":
						delete(comment, "user")
					case "edited report":
						comment["body"] = correlatedBody(p) + " modified"
					case "wrong review commit":
						comment["commit_id"] = strings.Repeat("e", 40)
					case "dismissed review":
						comment["state"] = "DISMISSED"
					case "credential echoed in review state":
						comment["state"] = "unexpected-private-fixture-state"
					case "invalid review commit":
						comment["commit_id"] = "abbrev"
					case "no report":
						putPublicationJSON(t, w, 200, []any{})
						return
					case "pagination is partial", "duplicate marker across pages":
						if r.URL.Query().Get("page") == "1" {
							relation := "next"
							if tc.name == "pagination is partial" {
								relation = "last"
							}
							w.Header().Set("Link", fmt.Sprintf("<%s%s?page=2&per_page=100>; rel=%q", origin, listPath, relation))
						} else {
							comment["id"] = 82
						}
					}
					putPublicationJSON(t, w, 200, []any{comment})
				default:
					t.Errorf("unexpected request to %s", r.URL)
					w.WriteHeader(404)
				}
			})
			got, err := adapter.FindPublication(t.Context(), p, publishMarker)
			if tc.want != "" {
				requirePublicationError(t, err, tc.want)
			} else if err != nil || got.Head != p.Head || got.AuthorID != 17 || got.PullID != p.PullID {
				t.Fatalf("wrong historical receipt %+v %v", got, err)
			}
			if got.ObjectID != tc.id {
				t.Fatalf("object ID changed or evidence lost: %+v, want %d", got, tc.id)
			}
			switch tc.name {
			case "dismissed review":
				if got.Review != "DISMISSED" || got.Head.SHA != p.Head.SHA {
					t.Fatalf("lost safe review evidence: %+v", got)
				}
			case "credential echoed in review state":
				raw, err := json.Marshal(got)
				if err != nil || strings.Contains(string(raw), "private-fixture") || got.Review != "" || got.Head.SHA != p.Head.SHA {
					t.Fatal("review receipt did not retain only safe evidence")
				}
			}
		})
	}
}

func TestDraftReconciliationAndPOSTDrift(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    scm.ErrorKind
		finding bool
		id      int64
	}{
		{"exact current draft", "", true, 73},
		{"changed branch at observation", scm.Incoherent, true, 73},
		{"credential echoed in draft metadata", scm.Incoherent, true, 73},
		{"oversize draft ref", scm.Incoherent, true, 73},
		{"draft head changed during POST", scm.Incoherent, false, 73},
		{"created PR unexpectedly ready", scm.Incoherent, false, 73},
		{"mismatched create API locator", scm.Incoherent, false, 0},
		{"missing base repository in creation", scm.Incoherent, false, 0},
		{"provider rejects create", scm.Protocol, false, 0},
		{"provider listing inaccessible", scm.Permission, true, 0},
		{"provider repo inaccessible", scm.Unavailable, true, 0},
		{"invalid listing item", scm.Protocol, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := publicationIntent(scm.PublishDraft)
			_, adapter := pubServer(t, func(origin string, w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case pubPrefix + "/user":
					putPublicationJSON(t, w, 200, map[string]int{"id": 17})
				case pubRepo:
					if tc.name == "provider repo inaccessible" {
						w.WriteHeader(404)
						return
					}
					putPublicationJSON(t, w, 200, wireRepository(p.Pull.Repository))
				case pubRepo + "/git/ref/heads/feature/nested":
					putPublicationJSON(t, w, 200, gitRef(p.Head))
				case pubRepo + "/git/ref/heads/main":
					putPublicationJSON(t, w, 200, gitRef(p.Base))
				case pubRepo + "/pulls":
					result := pubMetadata(p, origin)
					result["body"] = correlatedBody(p)
					switch tc.name {
					case "changed branch at observation", "draft head changed during POST":
						result["head"].(map[string]any)["sha"] = strings.Repeat("d", 40)
					case "credential echoed in draft metadata":
						head := result["head"].(map[string]any)
						head["ref"] = "feature/private-fixture/echo"
						head["repo"] = map[string]any{"id": 27, "full_name": "PRIVATE-FIXTURE/private-fixture"}
						head["sha"] = strings.Repeat("d", 40)
					case "oversize draft ref":
						result["head"].(map[string]any)["ref"] = strings.Repeat("x", 256)
					case "created PR unexpectedly ready":
						result["draft"] = false
					case "mismatched create API locator":
						result["url"] = origin + pubRepo + "/pulls/8"
					case "missing base repository in creation":
						delete(result["base"].(map[string]any), "repo")
					case "provider rejects create":
						w.WriteHeader(422)
						return
					case "provider listing inaccessible":
						w.WriteHeader(403)
						return
					case "invalid listing item":
						result["number"] = 0
					}
					if tc.finding {
						if r.Method != http.MethodGet || r.URL.Query().Get("head") != "owner:feature/nested" || r.URL.Query().Get("state") != "all" {
							t.Errorf("incorrect draft reconciliation %s %s", r.Method, r.URL)
						}
						putPublicationJSON(t, w, 200, []any{result})
					} else {
						if r.Method != http.MethodPost {
							t.Errorf("expected explicit create")
						}
						putPublicationJSON(t, w, 201, result)
					}
				default:
					t.Errorf("unexpected route %s", r.URL)
					w.WriteHeader(404)
				}
			})
			var got scm.PublicationReceipt
			var err error
			if tc.finding {
				got, err = adapter.FindPublication(t.Context(), p, publishMarker)
			} else {
				send, prepareErr := adapter.PreparePublication(t.Context(), p, publishMarker)
				if prepareErr != nil {
					t.Fatal(prepareErr)
				}
				got, err = send(t.Context())
			}
			if tc.want != "" {
				requirePublicationError(t, err, tc.want)
			} else if err != nil || got.Head != p.Head || got.Base != p.Base {
				t.Fatalf("bad draft evidence %+v %v", got, err)
			}
			if got.ObjectID != tc.id {
				t.Fatalf("bad remote identity %+v, want %d", got, tc.id)
			}
			if strings.Contains(tc.name, "changed") && got.Head == p.Head {
				t.Fatalf("drift got rebound: %+v", got)
			}
			switch tc.name {
			case "credential echoed in draft metadata":
				want := scm.PublicationRevision{Repository: scm.Repository{ID: 27}, SHA: strings.Repeat("d", 40)}
				if got.Head != want || got.Base != p.Base {
					t.Fatal("draft receipt did not retain only safe revision evidence")
				}
			case "oversize draft ref":
				want := p.Head
				want.Branch = ""
				if got.Head != want || got.Base != p.Base {
					t.Fatal("lost bounded draft evidence")
				}
			}
		})
	}
}

func TestDiscussionPOSTConfirmsResponseParentAndCommit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   scm.PublicationKind
		want   scm.ErrorKind
		object int64
	}{
		{"ok report response", scm.PublishReport, "", 81},
		{"wrong report parent", scm.PublishReport, scm.Incoherent, 0},
		{"missing report ID", scm.PublishReport, scm.Incoherent, 0},
		{"wrong report author", scm.PublishReport, scm.Incoherent, 81},
		{"wrong review parent", scm.PublishReview, scm.Incoherent, 0},
		{"missing review parent", scm.PublishReview, scm.Incoherent, 0},
		{"wrong review SHA", scm.PublishReview, scm.Incoherent, 81},
		{"wrong review disposition", scm.PublishReview, scm.Incoherent, 81},
		{"provider rejects review", scm.PublishReview, scm.Permission, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := publicationIntent(tc.kind)
			_, adapter := pubServer(t, func(origin string, w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case pubPrefix + "/user":
					putPublicationJSON(t, w, 200, map[string]int{"id": 17})
				case pubPull:
					putPublicationJSON(t, w, 200, pubMetadata(p, origin))
				case pubIssue + "/comments", pubPull + "/reviews":
					result := map[string]any{"id": 81, "body": correlatedBody(p), "user": map[string]int{"id": 17}}
					code := 201
					if p.Kind == scm.PublishReport {
						result["issue_url"] = origin + pubIssue
					} else {
						code = 200
						result["pull_request_url"] = origin + pubPull
						result["commit_id"] = p.Head.SHA
						result["state"] = "COMMENTED"
					}
					switch tc.name {
					case "wrong report parent":
						result["issue_url"] = origin + pubRepo + "/issues/8"
					case "missing report ID":
						delete(result, "id")
					case "wrong report author":
						result["user"] = map[string]int{"id": 99}
					case "wrong review parent":
						result["pull_request_url"] = origin + pubRepo + "/pulls/8"
					case "missing review parent":
						delete(result, "pull_request_url")
					case "wrong review SHA":
						result["commit_id"] = strings.Repeat("d", 40)
					case "wrong review disposition":
						result["state"] = "APPROVED"
					case "provider rejects review":
						code = 403
					}
					putPublicationJSON(t, w, code, result)
				default:
					t.Errorf("unexpected path %s", r.URL)
					w.WriteHeader(404)
				}
			})
			send, err := adapter.PreparePublication(t.Context(), p, publishMarker)
			if err != nil {
				t.Fatal(err)
			}
			got, err := send(t.Context())
			if tc.want != "" {
				requirePublicationError(t, err, tc.want)
			} else if err != nil || got.Head != p.Head || got.AuthorID != 17 || got.PullID != p.PullID {
				t.Fatalf("unexpected successful receipt %+v %v", got, err)
			}
			if got.ObjectID != tc.object {
				t.Fatalf("receipt scope %+v expected object %d", got, tc.object)
			}
		})
	}
}
