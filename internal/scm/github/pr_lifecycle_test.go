package github

import (
	"net/http"
	"strings"
	"testing"

	"github.com/contribyard/shipit/internal/scm"
)

func TestPRLifecyclePinsProviderFacts(t *testing.T) {
	for _, scenario := range []string{"external open", "owned open", "closed", "merged", "merged without time",
		"missing revision", "missing merge flag", "open with closure", "invalid status", "deleted open fork",
		"no access", "bad binding", "changed between reads", "removed between reads"} {
		t.Run(scenario, func(t *testing.T) {
			intent := publicationIntent(scm.PublishReview)
			intent.Base.SHA = strings.Repeat("b", 40)
			reads := 0
			sha := strings.Repeat("c", 40)
			_, provider := pubServer(t, func(origin string, w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet {
					t.Errorf("unexpected mutation %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusMethodNotAllowed)
					return
				}
				switch r.URL.Path {
				case pubPrefix + "/user":
					putPublicationJSON(t, w, http.StatusOK, map[string]any{"id": 17})
				case pubRepo:
					repo := intent.Pull.Repository
					if scenario == "bad binding" {
						repo.ID++
					}
					putPublicationJSON(t, w, http.StatusOK, wireRepository(repo))
				case pubPull:
					reads++
					facts := pubMetadata(intent, origin)
					facts["title"] = "Fresh requirements"
					facts["body"] = "Bounded evidence on this head."
					facts["merged"] = false
					switch scenario {
					case "no access":
						w.WriteHeader(http.StatusNotFound)
						return
					case "closed":
						facts["state"] = "closed"
						facts["merge_commit_sha"] = sha // Test merge SHA is not external merge proof.
					case "merged", "merged without time", "missing revision":
						facts["state"], facts["merged"] = "closed", true
						if scenario != "missing revision" {
							facts["merge_commit_sha"] = sha
						}
						if scenario == "merged" {
							facts["merged_at"] = "2026-01-02T03:04:05Z"
						}
						facts["head"].(map[string]any)["repo"] = nil
					case "missing merge flag":
						facts["state"] = "closed"
						delete(facts, "merged")
					case "open with closure":
						facts["closed_at"] = "2026-01-02T03:04:05Z"
					case "invalid status":
						facts["state"] = "unknown"
					case "deleted open fork":
						facts["head"].(map[string]any)["repo"] = nil
					case "changed between reads":
						if reads == 2 {
							facts["head"].(map[string]any)["sha"] = sha
						}
					case "removed between reads":
						if reads == 2 {
							w.WriteHeader(http.StatusNotFound)
							return
						}
					}
					putPublicationJSON(t, w, http.StatusOK, facts)
				default:
					t.Errorf("unexpected endpoint %s", r.URL.Path)
				}
			})
			external := scenario != "owned open"
			seen, source, err := provider.ObservePullLifecycle(t.Context(), intent.Pull, external)
			switch scenario {
			case "external open", "owned open", "closed", "merged", "merged without time":
				if err != nil || seen.PullRequest != intent.Pull || seen.ID != intent.PullID || seen.Head.SHA != intent.Head.SHA ||
					seen.Base.SHA != intent.Base.SHA {
					t.Fatalf("trusted lifecycle subject rejected: %+v %v", seen, err)
				}
				if external && *seen.State == "open" {
					if source.Title != "Fresh requirements" || source.Body != "Bounded evidence on this head." {
						t.Fatalf("lost external source context: %+v", source)
					}
				} else if source.Title != "" || source.Body != "" {
					t.Fatalf("unexpected requirements capture: %+v", source)
				}
				if strings.HasPrefix(scenario, "merged") {
					if seen.Merge == nil || *seen.Merge.SHA != sha || (seen.Merge.At != nil) != (scenario == "merged") {
						t.Fatalf("wrong external merge proof: %+v", seen.Merge)
					}
				} else if seen.Merge != nil {
					t.Fatalf("fabricated external merge: %+v", seen.Merge)
				}
			case "no access", "removed between reads":
				requirePublicationError(t, err, scm.Unavailable)
			default:
				requirePublicationError(t, err, scm.Incoherent)
			}
		})
	}
}
