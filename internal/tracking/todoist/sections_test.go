package todoist

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/flow"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func fixtureSection(id ResourceID, name string) Section {
	return Section{ID: id, ProjectID: "remote-project", Name: name}
}

type sectionServer struct {
	mu       sync.Mutex
	sections []Section
	writes   []string
	listFail bool
	apply    ResourceID
	lose     bool
	reject   bool
}

func (s *sectionServer) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	reply := func(value any) {
		if err := json.NewEncoder(w).Encode(value); err != nil && r.Context().Err() == nil {
			t.Error(err)
		}
	}
	wire := func(section Section) map[string]any {
		return map[string]any{"id": section.ID, "project_id": section.ProjectID, "name": section.Name,
			"is_archived": section.Archived, "is_deleted": section.Deleted}
	}
	switch r.URL.Path {
	case "/api/v1/projects/remote-project":
		reply(map[string]any{"id": "remote-project", "name": "Synthetic board", "is_archived": false, "is_deleted": false})
	case "/api/v1/sections":
		if s.listFail {
			http.NotFound(w, r)
			return
		}
		found := make([]any, 0, len(s.sections))
		for _, section := range s.sections {
			found = append(found, wire(section))
		}
		reply(map[string]any{"results": found, "next_cursor": nil})
	case "/api/v1/sync":
		commands := r.FormValue("commands")
		if commands == "" {
			reply(map[string]any{"user": map[string]string{"id": "actor-opaque"}})
			return
		}
		var batch []struct {
			UUID string            `json:"uuid"`
			Temp string            `json:"temp_id"`
			Kind string            `json:"type"`
			Args map[string]string `json:"args"`
		}
		if json.Unmarshal([]byte(commands), &batch) != nil || len(batch) != 1 || batch[0].Kind != sectionCreateKind ||
			batch[0].Args["project_id"] != "remote-project" {
			t.Error("unexpected synthetic section command")
			http.Error(w, "unexpected command", http.StatusBadRequest)
			return
		}
		first := len(s.writes) == 0
		s.writes = append(s.writes, commands)
		cmd := batch[0]
		if s.reject {
			reply(map[string]any{"sync_status": map[string]any{cmd.UUID: map[string]any{"error_code": 1, "error": "fixture rejection"}}})
			return
		}
		if first || len(s.sections) == 0 {
			s.sections = append(s.sections, fixtureSection(s.apply, cmd.Args["name"]))
			if s.lose {
				// The write took effect before a lost or incomplete receipt.
				reply(map[string]any{"sync_status": map[string]string{cmd.UUID: "ok"}})
				return
			}
		}
		reply(map[string]any{"sync_status": map[string]string{cmd.UUID: "ok"}, "temp_id_mapping": map[string]ResourceID{cmd.Temp: s.apply}})
	default:
		for _, section := range s.sections {
			if r.URL.Path == "/api/v1/sections/"+string(section.ID) {
				reply(wire(section))
				return
			}
		}
		http.NotFound(w, r)
	}
}

func TestTodoistFlowSectionCreateReplaysAcrossStoreReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flow.db")
	b, row, raw := backendFixtureAt(t, path)
	now := b.now()
	b.now = func() time.Time { return now }
	s := sectionServer{sections: []Section{fixtureSection("backlog", "Backlog")}, apply: "opaque-custom", lose: true}
	c := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { s.serve(t, w, r) })
	configure := func(owner project.ID) (tracking.FlowView, error) {
		return tracking.FlowView{ProjectID: owner, Source: "user", Definition: flow.Definition{
			Phases: []flow.Phase{{Name: "backlog"}, {Name: "review_2"}}, Done: "review_2",
		}}, nil
	}
	client := func(context.Context, string) (*Client, error) { return c, nil }
	b.client, b.configuredFlow = client, configure
	step := func() {
		t.Helper()
		row, raw, _ = b.readConnection(row.Project)
		checkBackend(t, b.advance(t.Context(), row, raw))
	}
	step() // New flow on an existing binding plans one missing section.
	step() // Provider applies it, but omits the mapping.
	ops, err := b.Operations(row.Project, "")
	checkBackend(t, err)
	if len(ops.Operations) != 1 || ops.Operations[0].State != uncertain || ops.Operations[0].Phase != "review_2" {
		t.Fatalf("missing durable section attempt: %+v", ops)
	}
	checkBackend(t, b.db.Close())
	db, err := store.Open(path)
	checkBackend(t, err)
	defer db.Close()
	b = NewBackend(db, tracking.NewLocal(db, b.now), client, b.now, configure)
	now = now.Add(pollInterval)
	step() // Replays the same command bytes without rediscovering its identity by name.
	step() // Verify the receipt ID and restore normal sync.
	current, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if current.Sections["review_2"] != "opaque-custom" || current.Sections[tracking.PhaseShip] != "ship" ||
		!current.Ready || current.Invalid || !current.FlowCard {
		t.Fatalf("flow change discarded an identity or failed verification: %+v", current)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.writes) != 2 || s.writes[0] != s.writes[1] || len(s.sections) != 2 {
		t.Fatalf("uncertain section was duplicated or retried with new intent: %+v", s.sections)
	}
}

func TestTodoistFlowSectionDiscoveryAndPreflight(t *testing.T) {
	for _, scenario := range []string{"ambiguous", "archived name", "reserved identity", "arrived", "list failed", "became ambiguous", "reordered", "retired task"} {
		t.Run(scenario, func(t *testing.T) {
			b, row, raw := backendFixture(t)
			row.Phases = []tracking.Phase{"intake", "backlog"}
			row.Invalid = true
			s := sectionServer{sections: []Section{fixtureSection("backlog", "Backlog")}}
			c := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { s.serve(t, w, r) })
			change := func(f func()) { s.mu.Lock(); defer s.mu.Unlock(); f() }
			switch scenario {
			case "ambiguous":
				change(func() {
					s.sections = append(s.sections, fixtureSection("i1", "intake"), fixtureSection("i2", "intake"))
				})
				if _, err := b.prepareSections(t.Context(), c, &row); !errors.Is(err, GapBinding) {
					t.Fatalf("ambiguous match: %v", err)
				}
			case "archived name":
				archived := fixtureSection("archived", "intake")
				archived.Archived = true
				change(func() { s.sections = append(s.sections, archived) })
				missing, err := b.prepareSections(t.Context(), c, &row)
				checkBackend(t, err)
				if missing != "intake" || row.Sections["intake"] != "" {
					t.Fatalf("archived placement reused: %q %+v", missing, row.Sections)
				}
			case "reserved identity":
				change(func() { s.sections = append(s.sections, fixtureSection("ship", "intake")) })
				if _, err := b.prepareSections(t.Context(), c, &row); !errors.Is(err, GapBinding) {
					t.Fatalf("old identity was reassigned: %v", err)
				}
			case "reordered":
				row.Sections = nil
				change(func() { s.sections = append(s.sections, fixtureSection("intake-id", "intake")) })
				checkBackend(t, b.recheckBinding(t.Context(), c, row, raw))
				current, _, err := b.readConnection(row.Project)
				checkBackend(t, err)
				if current.firstPhase() != "intake" || current.Sections["intake"] != "intake-id" || current.Invalid {
					t.Fatalf("reorder was not verified: %+v", current)
				}
			case "retired task":
				task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Existing card"})
				checkBackend(t, err)
				row.Phases = []tracking.Phase{"intake"}
				handled, err := b.exportTask(t.Context(), nil, row, raw, task, tracking.TaskRelationships{}, taskBinding{}, nil)
				checkBackend(t, err)
				if handled {
					t.Fatal("retired phase was projected")
				}
			default:
				checkBackend(t, b.recheckBinding(t.Context(), c, row, raw))
				current, head, err := b.readConnection(row.Project)
				checkBackend(t, err)
				change(func() {
					if scenario == "list failed" {
						s.listFail = true
						return
					}
					s.sections = append(s.sections, fixtureSection("arrived-id", "intake"))
					if scenario == "became ambiguous" {
						s.sections = append(s.sections, fixtureSection("second-id", "intake"))
					}
				})
				err = b.dispatchOperation(t.Context(), c, current, head)
				switch scenario {
				case "list failed":
					var status *HTTPError
					if !errors.As(err, &status) || status.Status != http.StatusNotFound {
						t.Fatalf("provider failure bypassed preflight: %v", err)
					}
				case "became ambiguous":
					if !errors.Is(err, GapBinding) {
						t.Fatalf("ambiguous preflight: %v", err)
					}
				case "arrived":
					checkBackend(t, err)
					ops, err := b.Operations(row.Project, "")
					checkBackend(t, err)
					if len(ops.Operations) != 1 || ops.Operations[0].State != superseded || ops.Operations[0].Attempts != 0 {
						t.Fatalf("late matching section was ignored: %+v", ops)
					}
				}
			}
			s.mu.Lock()
			defer s.mu.Unlock()
			if len(s.writes) != 0 {
				t.Fatal("section discovery sent an unauthorized command")
			}
		})
	}
}

func TestTodoistFlowSectionExplicitRecovery(t *testing.T) {
	b, row, raw := backendFixture(t)
	now := b.now()
	b.now = func() time.Time { return now }
	row.Ready, row.Phases = false, []tracking.Phase{"intake"}
	checkBackend(t, b.planSection(row, raw, "intake"))
	s := sectionServer{apply: "opaque-intake", lose: true,
		sections: []Section{fixtureSection("wrong-name", "Archived workflow")}}
	c := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { s.serve(t, w, r) })
	current := func() (connection, []byte) {
		t.Helper()
		seen, head, err := b.readConnection(row.Project)
		checkBackend(t, err)
		return seen, head
	}
	row, raw = current()
	opID := row.Active
	if err := b.MapCreation(row.Project, row.Generation, opID, "opaque-intake"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatalf("a never-attempted operation accepted a mapping: %v", err)
	}
	checkBackend(t, b.dispatchOperation(t.Context(), c, row, raw))
	now = now.Add(uuidWindow)
	row, raw = current()
	checkBackend(t, b.dispatchOperation(t.Context(), c, row, raw))
	row, raw = current()
	if row.Blocked != opID || row.State != uncertain || row.Ready {
		t.Fatalf("aged section operation did not retain its identity: %+v", row)
	}
	if err := b.recheckBinding(t.Context(), c, row, raw); !errors.Is(err, GapBinding) {
		t.Fatalf("unproved write was adopted, or its name was retried: %v", err)
	}
	for _, id := range []ResourceID{"missing-id", "wrong-name", "opaque-intake"} {
		checkBackend(t, b.MapCreation(row.Project, row.Generation, opID, id))
		row, raw = current()
		err := b.mapCreation(t.Context(), c, row, raw)
		if id == "missing-id" {
			var status *HTTPError
			if !errors.As(err, &status) || status.Status != http.StatusNotFound {
				t.Fatalf("missing observation: %v", err)
			}
			// Cancel this fixture request to exercise the next explicit decision.
			row.Mapping = nil
			checkBackend(t, b.saveConnection(raw, row, "fixture-dismiss-unavailable"))
		} else {
			checkBackend(t, err)
		}
		row, _ = current()
	}
	ops, err := b.Operations(row.Project, "")
	checkBackend(t, err)
	if row.Sections["intake"] != "opaque-intake" || row.Blocked != "" || len(ops.Operations) != 1 ||
		ops.Operations[0].Mapped != "opaque-intake" || ops.Operations[0].State != "observed" || ops.Operations[0].Attempts != 1 {
		t.Fatalf("verified mapping lost uncertain history: %+v, %+v", row, ops)
	}
}

func TestTodoistFlowSectionRejectsInvalidBindAndClosedStore(t *testing.T) {
	b, row, raw := backendFixture(t)
	if err := b.Bind(row.Project, Setup{RemoteProject: row.RemoteProject, Sections: map[tracking.Phase]ResourceID{"outside": "opaque"}}); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatalf("explicit binding outside the flow: %v", err)
	}
	if name := PhaseSectionName("overview"); name != "" {
		t.Fatalf("reserved phase name projected: %q", name)
	}
	row.Phases = []tracking.Phase{"intake"}
	invalidConfig := errors.New("unreadable fixture configuration")
	b.configuredFlow = func(project.ID) (tracking.FlowView, error) { return tracking.FlowView{}, invalidConfig }
	if err := b.Bind(row.Project, Setup{RemoteProject: row.RemoteProject}); !errors.Is(err, invalidConfig) {
		t.Fatalf("mixed configuration ignored: %v", err)
	}
	s := sectionServer{}
	c := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { s.serve(t, w, r) })
	checkBackend(t, b.db.Close())
	if _, err := b.prepareSections(t.Context(), c, &row); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("prepared a write without its journal: %v", err)
	}
	if err := b.planSection(row, raw, "intake"); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("planned a write without its journal: %v", err)
	}
	if err := b.Unbind(row.Project, row.Generation); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("unbind accepted without its identity store: %v", err)
	}
}

func TestTodoistFlowSectionPreservesVerifiedMappingAcrossRebind(t *testing.T) {
	b, row, raw := backendFixture(t)
	s := sectionServer{}
	for index, phase := range defaultPhases {
		s.sections = append(s.sections, fixtureSection(row.Sections[phase], PhaseSectionName(phase)))
		if index == 0 {
			s.sections = append(s.sections, fixtureSection("legacy", "Legacy"))
		}
	}
	c := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { s.serve(t, w, r) })
	key := providerKey(row.Origin, row.RemoteProject)
	saveFault(t, b, projectOwners, key, []byte(`{"unexpected":true}`))
	if err := b.Unbind(row.Project, row.Generation); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("malformed identity history was discarded: %v", err)
	}
	saveFault(t, b, projectOwners, key, []byte(`{"Local":"`+string(row.Project)+`","Account":"`+string(row.Account)+`"}`))
	checkBackend(t, b.setup(t.Context(), c, row, raw, row.Account))
	checkBackend(t, b.Unbind(row.Project, row.Generation))
	checkBackend(t, b.Bind(row.Project, Setup{RemoteProject: row.RemoteProject}))
	current, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	s.mu.Lock()
	oldNames := slices.Clone(s.sections)
	s.sections[0].Name = "Former Backlog"
	s.sections = append(s.sections, fixtureSection("replacement", "Backlog"))
	s.mu.Unlock()
	if err := b.setup(t.Context(), c, current, raw, row.Account); !errors.Is(err, GapBinding) {
		t.Fatalf("rebinding replaced the previously verified ID: %v", err)
	}
	s.mu.Lock()
	s.sections = oldNames
	s.mu.Unlock()
	current.Sections = nil // An absent map is also valid in an older persisted binding.
	checkBackend(t, b.setup(t.Context(), c, current, raw, row.Account))
	current, _, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if !current.Ready || current.Sections[tracking.PhaseBacklog] != row.Sections[tracking.PhaseBacklog] {
		t.Fatalf("rebind lost section mapping: %+v", current)
	}
}

func TestTodoistFlowSectionAliasedReceiptIsUncertain(t *testing.T) {
	b, row, raw := backendFixture(t)
	row.Phases = []tracking.Phase{"backlog", "intake"}
	checkBackend(t, b.planSection(row, raw, "intake"))
	s := sectionServer{apply: "backlog", sections: []Section{fixtureSection("backlog", "Backlog")}}
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { s.serve(t, w, r) })
	row, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	checkBackend(t, b.dispatchOperation(t.Context(), client, row, raw))
	current, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if current.State != uncertain || current.Sections["intake"] != "" || current.Sections["backlog"] != "backlog" {
		t.Fatalf("aliased receipt was trusted: %+v", current)
	}
}

func TestTodoistRejectedSectionWaitsForExplicitRetry(t *testing.T) {
	b, row, raw := backendFixture(t)
	row.Phases = []tracking.Phase{"intake"}
	s := sectionServer{apply: "opaque-intake", reject: true}
	c := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { s.serve(t, w, r) })
	checkBackend(t, b.recheckBinding(t.Context(), c, row, raw))
	refresh := func() {
		t.Helper()
		next, head, err := b.readConnection(row.Project)
		checkBackend(t, err)
		row, raw = next, head
	}
	refresh()
	opID := row.Active
	checkBackend(t, b.dispatchOperation(t.Context(), c, row, raw))
	refresh()
	checkBackend(t, b.dispatchOperation(t.Context(), c, row, raw)) // Fence the known rejection.
	refresh()
	if row.Blocked != opID || row.Active != "" || row.State != failed {
		t.Fatalf("provider rejection did not wait for user retry: %+v", row)
	}
	if err := b.recheckBinding(t.Context(), c, row, raw); !errors.Is(err, GapBinding) {
		t.Fatalf("binding bypassed rejected section journal: %v", err)
	}
	checkBackend(t, b.Request(row.Project, true))
	refresh()
	s.mu.Lock()
	s.reject = false
	s.mu.Unlock()
	checkBackend(t, b.dispatchOperation(t.Context(), c, row, raw))
	refresh()
	if row.Blocked != "" || row.Sections["intake"] != "opaque-intake" {
		t.Fatalf("explicit retry failed to bind the same section intent: %+v", row)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.writes) != 2 || s.writes[0] != s.writes[1] {
		t.Fatal("rejected section was retried with a new command")
	}
}

func TestTodoistSectionPlanUsesAcceptedRepositoryFlow(t *testing.T) {
	b, row, raw := backendFixture(t)
	root := t.TempDir()
	manifestFile := filepath.Join(root, flow.RepositoryFile)
	writeManifest := func(body string) *flow.Manifest {
		t.Helper()
		checkBackend(t, os.WriteFile(manifestFile, []byte(body), 0600))
		manifest, err := flow.ReadRepository(root)
		checkBackend(t, err)
		return manifest
	}
	accepted := writeManifest(`{"phases":[{"name":"backlog"},{"name":"review"}],"done":"review"}`)
	candidate := writeManifest(`{"phases":[{"name":"backlog"},{"name":"unapproved"}],"done":"unapproved"}`)
	view := tracking.FlowView{ProjectID: row.Project, Source: "default", Definition: flow.Default(), Repository: accepted}
	view, err := b.local.ReviewFlow(view, accepted, accepted.Digest)
	checkBackend(t, err)
	view.Repository = candidate
	paused, err := b.local.ReviewFlow(view, candidate, "")
	checkBackend(t, err)
	if len(paused.Paused) == 0 {
		t.Fatal("fixture did not observe an unaccepted repository change")
	}

	s := sectionServer{apply: "approved-review", sections: []Section{fixtureSection("backlog", "Backlog")}}
	c := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { s.serve(t, w, r) })
	b.client = func(context.Context, string) (*Client, error) { return c, nil }
	checkBackend(t, b.advance(t.Context(), row, raw))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if !slices.Equal(row.Phases, []tracking.Phase{"backlog", "review"}) {
		t.Fatalf("unaccepted phase entered section mapping: %+v", row)
	}

	// Acceptance changes after the plan but before dispatch. The former
	// phase operation must be superseded without sending it to Todoist.
	_, err = b.local.ReviewFlow(paused, candidate, candidate.Digest)
	checkBackend(t, err)
	checkBackend(t, b.advance(t.Context(), row, raw))
	ops, err := b.Operations(row.Project, "")
	checkBackend(t, err)
	if len(ops.Operations) != 1 || ops.Operations[0].Phase != "review" ||
		ops.Operations[0].State != superseded || ops.Operations[0].Attempts != 0 {
		t.Fatalf("superseded flow sent its old section intent: %+v", ops)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.writes) != 0 {
		t.Fatal("section creation escaped the flow revision fence")
	}
}
