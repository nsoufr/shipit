package todoist

import (
	"context"
	jsonv1 "encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/contribyard/shipit/internal/config"
	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/store"
	"github.com/contribyard/shipit/internal/tracking"
)

func TestTodoistBackendCorruptConnectionIsNotUsable(t *testing.T) {
	b, row, _ := backendFixture(t)
	saveFault(t, b, connectionRecords, string(row.Project), []byte(`{"unsupported":true}`))
	check := func(err error) {
		t.Helper()
		if !errors.Is(err, store.ErrCorrupt) {
			t.Fatalf("corruption not fenced: %v", err)
		}
	}
	check(b.Bind(row.Project, row.Setup))
	check(b.Request(row.Project, true))
	check(b.Unbind(row.Project, row.Generation))
	_, err := b.Status(row.Project, "todoist")
	check(err)
	_, err = b.Sweep(t.Context(), "")
	check(err)
	_, _, err = b.Issues(row.Project, "")
	check(err)
	check(b.MapCreation(row.Project, row.Generation, newUUID(), "selected-id"))
	check(b.Resolve(row.Project, "issue", 1, "acknowledge"))
}

func TestTodoistBackendInvalidRecordsAndExpiredAuthority(t *testing.T) {
	t.Run("cancel and store failure", func(t *testing.T) {
		b, row, raw := backendFixture(t)
		b.client = func(context.Context, string) (*Client, error) { return nil, ErrCredential }
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := b.advance(ctx, row, raw); !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		checkBackend(t, b.db.Close())
		if _, err := b.Sweep(t.Context(), ""); !errors.Is(err, store.ErrClosed) {
			t.Fatal(err)
		}
		if b.local.EffectiveTrackingBackend(row.Project, config.Local) != "" {
			t.Fatal("closed store became local authority")
		}
		if _, _, err := b.taskByLocal(row, tracking.TaskID(strings.Repeat("a", 32))); !errors.Is(err, store.ErrClosed) {
			t.Fatal(err)
		}
		if _, err := b.unresolved(row); !errors.Is(err, store.ErrClosed) {
			t.Fatal(err)
		}
		if err := b.export(t.Context(), nil, row, raw); !errors.Is(err, store.ErrClosed) {
			t.Fatal(err)
		}
		if _, _, err := b.Issues(row.Project, ""); !errors.Is(err, store.ErrClosed) {
			t.Fatal(err)
		}
	})
	t.Run("foreign generation", func(t *testing.T) {
		b, row, raw := backendFixture(t)
		row.Active = newUUID()
		if err := b.dispatchOperation(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
			t.Fatal(err)
		}
		op := operation{ID: row.Active, Generation: newUUID(), Entries: []journalCommand{{Kind: taskCreateKind}}}
		write := tracking.TodoistReplicaChange{}
		write.Put(row.journalNamespace(), op.ID, op)
		checkBackend(t, b.commit(row, "foreign-generation-fixture", write))
		if err := b.dispatchOperation(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
			t.Fatal(err)
		}
		row.Blocked = op.ID
		if _, err := b.observeFencedOperation(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
			t.Fatal(err)
		}
		saveFault(t, b, row.journalNamespace(), op.ID, []byte(`{"operation_invalid":null}`))
		if err := b.dispatchOperation(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
			t.Fatal(err)
		}
		if _, err := b.Operations(row.Project, ""); !errors.Is(err, store.ErrCorrupt) {
			t.Fatal(err)
		}
		if _, err := b.observeFencedOperation(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
			t.Fatal(err)
		}
	})
	t.Run("misbound identities", func(t *testing.T) {
		b, row, _ := backendFixture(t)
		one := importFixtureTask(t, b, row, fixtureRemote("first", row.RemoteProject, "", false))
		two := importFixtureTask(t, b, row, fixtureRemote("second", row.RemoteProject, "", false))
		saveFault(t, b, row.bindingNamespace("task"), string(one.Local), []byte(`"second"`))
		if _, _, err := b.taskByLocal(row, one.Local); !errors.Is(err, store.ErrCorrupt) {
			t.Fatal(err)
		}
		write := tracking.TodoistReplicaChange{}
		if err := b.bindIdentity(row, "task", string(two.Local), "third", two, nil, &write); !errors.Is(err, tracking.ErrConflict) || len(write.Changes) != 0 {
			t.Fatalf("identity alias accepted: %v %+v", err, write)
		}
		saveFault(t, b, row.bindingNamespace("task"), string(two.Local), []byte(`{}`))
		if err := b.bindIdentity(row, "task", string(two.Local), "third", two, nil, &write); !errors.Is(err, store.ErrCorrupt) {
			t.Fatal(err)
		}
	})
	t.Run("atomic encoding and CAS", func(t *testing.T) {
		b, row, raw := backendFixture(t)
		write := tracking.TodoistReplicaChange{}
		write.Put("fixture", "bad", jsontext.Value(`invalid-json`))
		if err := b.commit(row, "invalid-encoder", write); err == nil {
			t.Fatal("malformed metadata was persisted")
		}
		again, _, err := b.readConnection(row.Project)
		checkBackend(t, err)
		if again.Generation != row.Generation {
			t.Fatal("encoding failure corrupted connection")
		}
		checkBackend(t, b.Request(row.Project, false))
		if err := b.saveConnection(raw, row, "stale-write"); !errors.Is(err, tracking.ErrConflict) {
			t.Fatal(err)
		}
	})
}

func TestTodoistBackendPendingDeltaRejections(t *testing.T) {
	b, row, raw := backendFixture(t)
	full := false
	projectWire := jsontext.Value(`{"id":"remote-project","name":"Fixture","is_deleted":false,"is_archived":false}`)
	sectionWire := jsontext.Value(`{"id":"qa","project_id":"remote-project","name":"Renamed QA","is_deleted":false,"is_archived":false}`)
	for _, d := range []delta{
		{Token: "bad", Full: &full, Projects: []jsontext.Value{projectWire, projectWire}},
		{Token: "bad", Full: &full, Tasks: []jsontext.Value{jsontext.Value(`{"id":"malformed"}`)}},
		{Token: "bad", Full: &full, Notes: []jsontext.Value{jsontext.Value(`{"id":"malformed","is_deleted":false}`)}},
	} {
		if err := b.stageChanges(row, raw, d); !errors.Is(err, ErrProtocol) {
			t.Fatalf("malformed provider payload expected: %v", err)
		}
	}
	checkBackend(t, b.stageChanges(row, raw, delta{Token: "new", Full: &full, Sections: []jsontext.Value{sectionWire}}))
	row, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	pending := row.Pending
	checkBackend(t, b.applyPending(row, raw))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if row.Token != "new" || !row.Invalid || row.Pending != "" {
		t.Fatalf("invalid binding not quarantined: %+v", row)
	}
	row.Pending = pending
	if err := b.applyPending(row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	saveFault(t, b, row.pendingNamespace(), pending, []byte(`{"bogus":true}`))
	if err := b.applyPending(row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	write := tracking.TodoistReplicaChange{}
	write.Put(row.pendingNamespace(), pending, pendingChanges{Generation: row.Generation, Count: 1})
	checkBackend(t, b.commit(row, "fixture-missing-staged-resource", write))
	if err := b.applyPending(row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
}

func TestTodoistFencedMutationObservesProviderWithoutFakeReceipt(t *testing.T) {
	for _, scenario := range []string{"no response", "absent", "different", "observed"} {
		t.Run(scenario, func(t *testing.T) {
			b, row, raw := backendFixture(t)
			wire := fixtureRemote("observed-task", row.RemoteProject, "", false)
			link := importFixtureTask(t, b, row, wire)
			remoteHead := changeFixtureTask(t, wire, "content", "Agreed title")
			id, err := identity(remoteHead)
			checkBackend(t, err)
			var parsed Task
			if err := parsed.UnmarshalJSON(remoteHead); err != nil {
				t.Fatal(err)
			}
			op := operation{ID: newUUID(), Generation: row.Generation, Account: row.Account, Origin: row.Origin, RemoteProject: row.RemoteProject,
				State: uncertain, Task: link.Local, Before: &writeObservation{Task: id.ID}, Position: remotePosition(parsed), Baseline: draftOf(parsed)}
			row.Blocked = op.ID
			write := tracking.TodoistReplicaChange{}
			write.Put(row.journalNamespace(), op.ID, op)
			write.Put(connectionRecords, string(row.Project), row)
			checkBackend(t, b.commit(row, "fixture-fenced-edit", write))
			row, raw, err = b.readConnection(row.Project)
			checkBackend(t, err)
			client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" {
					t.Error("fenced operation retried an unverified write")
				}
				switch scenario {
				case "no response":
					http.Error(w, "not available", 503)
				case "absent":
					http.NotFound(w, r)
				case "different":
					_, _ = w.Write(wire)
				default:
					_, _ = w.Write(remoteHead)
				}
			})
			hit, err := b.observeFencedOperation(t.Context(), client, row, raw)
			if scenario == "no response" {
				row.Reading = true
				if chained := b.reconcile(t.Context(), client, row, raw); chained == nil {
					t.Fatal("fenced readback failure was ignored")
				}
			}
			if scenario == "no response" {
				var status *HTTPError
				if hit || !errors.As(err, &status) || status.Status != 503 {
					t.Fatalf("transport error lost: %t %v", hit, err)
				}
				return
			}
			checkBackend(t, err)
			if hit != (scenario == "observed") {
				t.Fatalf("bad readback inference: %t", hit)
			}
			if hit {
				after, _, err := readRow[operation](b.db, row.journalNamespace(), op.ID)
				checkBackend(t, err)
				if after.State != "observed" || len(after.Entries) != 0 {
					t.Fatalf("readback fabricated command receipt: %+v", after)
				}
			}
		})
	}
}

func TestTodoistBackendSafeFailureReasons(t *testing.T) {
	now := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC)
	for _, test := range []struct {
		err  error
		hint string
	}{
		{store.ErrCorrupt, "local-integrity"}, {tracking.ErrInvalid, "invalid-sync-plan"}, {ErrLimit, "provider-limit"},
	} {
		hint, next := providerProblem(test.err, now)
		if hint != test.hint || !next.Equal(now.Add(pollInterval)) {
			t.Fatalf("failure visibility: %s %v", hint, next)
		}
	}
	for _, entry := range []journalCommand{
		{Wire: `{}`}, {Wire: `{"type":"unsupported","uuid":"ec6cf0d5-4c4c-433f-95c6-dc10971175c4","args":{}}`, UUID: "ec6cf0d5-4c4c-433f-95c6-dc10971175c4", Type: "unsupported"},
		{Wire: `{"type":"item_add","uuid":"ec6cf0d5-4c4c-433f-95c6-dc10971175c4","args":{}}`, UUID: "ec6cf0d5-4c4c-433f-95c6-dc10971175c4", Type: "item_add", Kind: "item_add"},
	} {
		if _, err := entry.command(); !errors.Is(err, store.ErrCorrupt) {
			t.Fatalf("invalid persisted command accepted: %v", err)
		}
	}
}

func saveFault(t *testing.T, b *Backend, namespace, key string, value []byte) {
	t.Helper()
	checkBackend(t, b.db.Write([]store.Change{{Namespace: namespace, Key: key, Value: value}},
		[]store.NewEvent{{Namespace: "fault-fixture", Data: []byte("synthetic record fault")}}))
}

func TestTodoistHistoricalReceiptSurvivesBindingReplacement(t *testing.T) {
	b, row, raw := backendFixture(t)
	task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Original"})
	checkBackend(t, err)
	checkBackend(t, b.export(t.Context(), nil, row, raw))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	rootOperation := row.Active
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		old, _, err := readRow[operation](b.db, row.journalNamespace(), rootOperation)
		if err != nil || old.State != uncertain {
			t.Error("send lacked durable dispatch fence", err)
			return
		}
		if err := b.Unbind(row.Project, row.Generation); err != nil {
			t.Error(err)
			return
		}
		next := row.Setup
		next.RemoteProject = "replacement-remote"
		if err := b.Bind(row.Project, next); err != nil {
			t.Error(err)
			return
		}
		_, _ = fmt.Fprintf(w, `{"sync_status":{%q:"ok"},"temp_id_mapping":{%q:"original-receipt"}}`, old.Entries[0].UUID, old.Entries[0].Temp)
	})
	checkBackend(t, b.dispatchOperation(t.Context(), client, row, raw))
	replacement, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	oldMapping, _, err := b.taskByLocal(row, task.ID)
	checkBackend(t, err)
	newMapping, _, err := b.taskByLocal(replacement, task.ID)
	checkBackend(t, err)
	op, _, err := readRow[operation](b.db, row.journalNamespace(), rootOperation)
	checkBackend(t, err)
	if replacement.Generation == row.Generation || replacement.Ready || newMapping.Remote != "" ||
		oldMapping.Remote != "original-receipt" || op.State != confirmed || op.Generation != row.Generation {
		t.Fatalf("old acknowledgement marked a new source ready: %+v %+v %+v %+v", replacement, oldMapping, newMapping, op)
	}
}

func TestTodoistAliasReceiptCannotInventSecondBinding(t *testing.T) {
	b, row, raw := backendFixture(t)
	existing := importFixtureTask(t, b, row, fixtureRemote("already-bound", row.RemoteProject, "", false))
	task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Different local task"})
	checkBackend(t, err)
	current, graph, checks, err := b.local.TodoistTaskSource(row.Project, task.ID)
	checkBackend(t, err)
	ok, err := b.exportTask(t.Context(), nil, row, raw, current, graph, taskBinding{}, checks)
	checkBackend(t, err)
	if !ok {
		t.Fatal("did not plan distinct creation")
	}
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	op, _, err := readRow[operation](b.db, row.journalNamespace(), row.Active)
	checkBackend(t, err)
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"sync_status":{%q:"ok"},"temp_id_mapping":{%q:"already-bound"}}`, op.Entries[0].UUID, op.Entries[0].Temp)
	})
	checkBackend(t, b.dispatchOperation(t.Context(), client, row, raw))
	history, _, err := readRow[operation](b.db, row.journalNamespace(), op.ID)
	checkBackend(t, err)
	first, _, err := b.taskByRemote(row, "already-bound")
	checkBackend(t, err)
	other, _, err := b.taskByLocal(row, task.ID)
	checkBackend(t, err)
	if history.State != uncertain || history.Entries[0].Receipt.Outcome != Succeeded || first.Local != existing.Local || other.Local != "" {
		t.Fatalf("alias acknowledgement created a duplicate binding: %+v %+v %+v", history, first, other)
	}
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	checkBackend(t, b.dispatchOperation(t.Context(), nil, row, raw))
	row, _, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if row.Blocked != op.ID || row.Active != "" {
		t.Fatalf("already acknowledged alias was still sendable: %+v", row)
	}
}

func TestTodoistUncertainAttemptClockChanges(t *testing.T) {
	for _, step := range []int{2, 4} {
		t.Run(fmt.Sprint(step), func(t *testing.T) {
			b, row, raw := backendFixture(t)
			_, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Safe retry"})
			checkBackend(t, err)
			checkBackend(t, b.export(t.Context(), nil, row, raw))
			row, raw, err = b.readConnection(row.Project)
			checkBackend(t, err)
			op, _, err := readRow[operation](b.db, row.journalNamespace(), row.Active)
			checkBackend(t, err)
			clock := b.now()
			op.FirstAttempt = clock.Add(-uuidWindow + uuidReplayMargin + time.Second)
			op.State, op.Attempts = uncertain, 1
			write := tracking.TodoistReplicaChange{}
			write.Put(row.journalNamespace(), op.ID, op)
			checkBackend(t, b.commit(row, "fixture-earlier-attempt", write))
			calls := 0
			b.now = func() time.Time {
				calls++
				if calls >= step {
					return clock.Add(2 * time.Second)
				}
				return clock
			}
			checkBackend(t, b.dispatchOperation(t.Context(), nil, row, raw))
			history, _, err := readRow[operation](b.db, row.journalNamespace(), op.ID)
			checkBackend(t, err)
			if !history.FirstAttempt.Equal(op.FirstAttempt) || history.State != uncertain {
				t.Fatalf("clock jump changed original timestamp: %+v", history)
			}
			after, _, err := b.readConnection(row.Project)
			checkBackend(t, err)
			if after.Active != "" || after.Blocked != op.ID {
				t.Fatalf("expired attempt can still transmit: %+v", after)
			}
		})
	}
}

func TestTodoistAccountProofExpiryAndReplacement(t *testing.T) {
	b, _, _ := backendFixture(t)
	var firstReads, secondReads atomic.Int32
	first := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		firstReads.Add(1)
		_, _ = fmt.Fprint(w, `{"user":{"id":"first-account"}}`)
	})
	second := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		secondReads.Add(1)
		_, _ = fmt.Fprint(w, `{"user":{"id":"second-account"}}`)
	})
	now := b.now()
	b.now = func() time.Time { return now }
	var candidate *Client = first
	b.client = func(context.Context, string) (*Client, error) { return candidate, nil }
	client, account, err := b.authorizedClient(t.Context(), "fixture")
	checkBackend(t, err)
	if client != first || account != "first-account" {
		t.Fatalf("wrong verified actor: %s", account)
	}
	freshObject, err := NewClient("synthetic-fixture-token", first.origin.String())
	checkBackend(t, err)
	candidate = freshObject
	client, account, err = b.authorizedClient(t.Context(), "fixture")
	checkBackend(t, err)
	if client != first || firstReads.Load() != 1 {
		t.Fatal("cache did not keep exact proved client")
	}
	candidate = second
	client, account, err = b.authorizedClient(t.Context(), "fixture")
	checkBackend(t, err)
	if client != second || account != "second-account" || secondReads.Load() != 1 {
		t.Fatal("endpoint change retained stale proof")
	}
	now = now.Add(accountProofTTL)
	_, _, err = b.authorizedClient(t.Context(), "fixture")
	checkBackend(t, err)
	if secondReads.Load() != 2 {
		t.Fatal("expired proof reused")
	}
	b.forgetAuthentication("fixture", &HTTPError{Status: 401})
	_, _, err = b.authorizedClient(t.Context(), "fixture")
	checkBackend(t, err)
	if secondReads.Load() != 3 {
		t.Fatal("rejected authentication did not discard proof")
	}
	b.client = func(context.Context, string) (*Client, error) { return nil, ErrCredential }
	if _, _, err = b.authorizedClient(t.Context(), "fixture"); !errors.Is(err, ErrCredential) {
		t.Fatal(err)
	}
	b.client = func(context.Context, string) (*Client, error) { return candidate, nil }
	_, _, err = b.authorizedClient(t.Context(), "fixture")
	checkBackend(t, err)
	if secondReads.Load() != 4 {
		t.Fatal("credential trust failure did not invalidate cached proof")
	}
}

func TestTodoistBoundWorkflowConflictsAndLocalGraphFences(t *testing.T) {
	for _, change := range []string{"direct move", "external completion", "stale graph", "malformed observation"} {
		t.Run(change, func(t *testing.T) {
			b, row, _ := backendFixture(t)
			wire := fixtureRemote("workflow-link", row.RemoteProject, "", false)
			link := importFixtureTask(t, b, row, wire)
			moved := changeFixtureTask(t, wire, "section_id", "ship")
			if change == "external completion" {
				moved = changeFixtureTask(t, moved, "checked", true)
			}
			id, err := identity(moved)
			checkBackend(t, err)
			write, err := b.observeTask(row, id, moved)
			checkBackend(t, err)
			checkBackend(t, b.commit(row, "observed-workflow-disagreement", write))
			issues, _, err := b.Issues(row.Project, "")
			checkBackend(t, err)
			if len(issues) != 1 || issues[0].Reason != conflictWorkflow {
				t.Fatalf("expected workflow disagreement: %+v", issues)
			}
			issue := issues[0]
			before, err := b.local.GetTask(row.Project, link.Local)
			checkBackend(t, err)
			switch change {
			case "stale graph":
				parent, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Canonical parent"})
				checkBackend(t, err)
				checkBackend(t, b.local.AttachTask(row.Project, link.Local, parent.ID))
				if err := b.Resolve(row.Project, issue.ID, issue.Version, "project-local"); !errors.Is(err, tracking.ErrConflict) {
					t.Fatalf("stale graph decision: %v", err)
				}
				current, _, err := b.Issues(row.Project, "")
				checkBackend(t, err)
				if current[0].Version != issue.Version+1 {
					t.Fatalf("conflict was left impossible to resolve: %+v", current)
				}
			case "malformed observation":
				link, _, err = b.taskByRemote(row, id.ID)
				checkBackend(t, err)
				link.Latest = jsontext.Value(`{}`)
				current, _, err := readRow[syncIssue](b.db, row.issueNamespace(), issue.ID)
				checkBackend(t, err)
				current.Observation = link.Latest
				write := tracking.TodoistReplicaChange{}
				write.Put(row.identityNamespace("task"), providerKey("", id.ID), link)
				write.Put(row.issueNamespace(), issue.ID, current)
				checkBackend(t, b.commit(row, "fixture-unreadable-observation", write))
				if err := b.Resolve(row.Project, issue.ID, issue.Version, "project-local"); !errors.Is(err, ErrProtocol) {
					t.Fatal(err)
				}
				if _, _, err := b.Issues(row.Project, ""); !errors.Is(err, store.ErrCorrupt) {
					t.Fatalf("issue listing published a malformed observation: %v", err)
				}
			case "external completion":
				if err := b.Resolve(row.Project, issue.ID, issue.Version, "project-local"); !errors.Is(err, tracking.ErrInvalid) {
					t.Fatal(err)
				}
				checkBackend(t, b.Resolve(row.Project, issue.ID, issue.Version, "acknowledge"))
			default:
				if err := b.Resolve(row.Project, issue.ID, issue.Version, "adopt-content"); !errors.Is(err, tracking.ErrInvalid) {
					t.Fatal(err)
				}
				checkBackend(t, b.Resolve(row.Project, issue.ID, issue.Version, "project-local"))
			}
			after, err := b.local.GetTask(row.Project, link.Local)
			checkBackend(t, err)
			if after.DecisionVersion != before.DecisionVersion || after.Revision != before.Revision || after.Phase != tracking.PhaseBacklog || after.Delivery.State != "" {
				t.Fatalf("remote workflow resolution granted local phase authority: %+v", after)
			}
		})
	}
}

func TestTodoistPhaseWritePreflightRejectsChangedProviderTopology(t *testing.T) {
	for _, scenario := range []string{"native parent unavailable", "native parent completed", "native parent active", "new native child", "pagination failed", "scope changed", "content changed"} {
		t.Run(scenario, func(t *testing.T) {
			b, row, raw := backendFixture(t)
			parent := ResourceID("")
			native := strings.HasPrefix(scenario, "native parent")
			if native {
				parent = "native-parent"
				importFixtureTask(t, b, row, fixtureRemote(parent, row.RemoteProject, "", false))
			}
			wire := fixtureRemote("foreground", row.RemoteProject, parent, false)
			link := importFixtureTask(t, b, row, wire)
			var calls atomic.Int32
			client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/tasks/foreground":
					if scenario == "scope changed" {
						_, _ = w.Write(changeFixtureTask(t, wire, "project_id", "other-scope"))
						return
					}
					if scenario == "content changed" {
						_, _ = w.Write(changeFixtureTask(t, wire, "content", "External edit"))
						return
					}
					_, _ = w.Write(wire)
				case "/api/v1/tasks/native-parent":
					if scenario == "native parent unavailable" {
						http.NotFound(w, r)
						return
					}
					p := fixtureRemote(parent, row.RemoteProject, "", false)
					if scenario == "native parent completed" {
						p = changeFixtureTask(t, p, "completed_at", "2026-12-01T10:10:00Z")
					}
					_, _ = w.Write(p)
				case "/api/v1/tasks":
					if scenario == "pagination failed" {
						http.Error(w, "unavailable", 503)
						return
					}
					_, _ = fmt.Fprintf(w, `{"results":[%s],"next_cursor":null}`, fixtureRemote("new-native-child", row.RemoteProject, "foreground", false))
				default:
					calls.Add(1)
					http.Error(w, "mutation forbidden", 400)
				}
			})
			task, graph, checks, err := b.local.TodoistTaskSource(row.Project, link.Local)
			checkBackend(t, err)
			op := operation{Task: task.ID, Revision: task.Revision, Source: graphSource(graph),
				Before: &writeObservation{Task: link.Remote, Content: link.Base, Position: link.Position}}
			var cmd Command
			if native {
				description := "Updated report"
				cmd, err = UpdateTask(OperationID(newUUID()), Existing(link.Remote), TaskFields{Description: &description})
			} else {
				cmd, err = MoveTask(OperationID(newUUID()), Existing(link.Remote), Location{Section: Existing(row.Sections[tracking.PhaseBuild])})
			}
			checkBackend(t, err)
			if scenario == "native parent active" {
				if ok, err := b.verifyWrite(t.Context(), client, row, op, nil); !ok || err != nil {
					t.Fatalf("valid native content fence: %t %v", ok, err)
				}
				return
			}
			checkBackend(t, b.plan(row, raw, op, checks, cmd))
			row, raw, err = b.readConnection(row.Project)
			checkBackend(t, err)
			err = b.dispatchOperation(t.Context(), client, row, raw)
			if scenario == "pagination failed" || scenario == "native parent unavailable" {
				var httpErr *HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("expected visibility failure: %v", err)
				}
			} else {
				checkBackend(t, err)
				ops, err := b.Operations(row.Project, "")
				checkBackend(t, err)
				if ops.Operations[0].State != superseded {
					t.Fatalf("prepared change still sendable: %+v", ops)
				}
			}
			if calls.Load() != 0 {
				t.Fatal("stale topology was written")
			}
		})
	}
}

func TestTodoistLifecycleDeltaKeepsOriginalAndVerifiedCommentOwnership(t *testing.T) {
	b, row, raw := backendFixture(t)
	taskWire := fixtureRemote("old-item", row.RemoteProject, "", false)
	imported := importFixtureTask(t, b, row, taskWire)
	other := importFixtureTask(t, b, row, fixtureRemote("other-item", row.RemoteProject, "", false))
	note := jsontext.Value(`{"id":"known-note","item_id":"old-item","posted_uid":"author","content":"immutable comment","is_deleted":false}`)
	noteInfo, err := identity(note)
	checkBackend(t, err)
	noteWrite, err := b.observeNote(row, noteInfo, note)
	checkBackend(t, err)
	checkBackend(t, b.commit(row, "fixture-note", noteWrite))
	tombstone := jsontext.Value(`{"id":"known-note","is_deleted":true}`)
	moved := changeFixtureTask(t, taskWire, "project_id", "outside-project")
	missing := jsontext.Value(`{"id":"unknown-task-lifecycle","is_deleted":true}`)
	active := false
	d := delta{Token: "observed-token", Full: &active, Tasks: []jsontext.Value{moved, missing},
		Notes: []jsontext.Value{tombstone, jsontext.Value(`{"id":"another-note","item_id":"other-item","content":"from another verified task","is_deleted":false}`)}}
	checkBackend(t, b.stageChanges(row, raw, d))
	for range 3 {
		row, raw, err = b.readConnection(row.Project)
		checkBackend(t, err)
		checkBackend(t, b.reconcile(t.Context(), nil, row, raw))
	}
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if row.Token != d.Token || row.Pending != "" {
		t.Fatalf("verified lifecycle delta lost checkpoint: %+v", row)
	}
	comments, err := b.local.ListComments(row.Project, imported.Local, tracking.PageRequest{})
	checkBackend(t, err)
	if len(comments.Items) != 1 || comments.Items[0].Body != "immutable comment" {
		t.Fatalf("tombstone erased local history: %+v", comments)
	}
	comments, err = b.local.ListComments(row.Project, other.Local, tracking.PageRequest{})
	checkBackend(t, err)
	if len(comments.Items) != 1 || comments.Items[0].Body != "from another verified task" {
		t.Fatalf("known comment scope lost: %+v", comments)
	}
	badOwner := changeFixtureTask(t, note, "item_id", "other-item")
	badID, err := identity(badOwner)
	checkBackend(t, err)
	if _, err := b.observeNote(row, badID, badOwner); !errors.Is(err, ErrProtocol) {
		t.Fatalf("bound note reassigned: %v", err)
	}
	badBody := changeFixtureTask(t, note, "content", 8)
	badID, err = identity(badBody)
	checkBackend(t, err)
	if _, err := b.observeNote(row, badID, badBody); !errors.Is(err, ErrProtocol) {
		t.Fatal(err)
	}
	issues, _, err := b.Issues(row.Project, "")
	checkBackend(t, err)
	if len(issues) != 1 || issues[0].Task != imported.Local || issues[0].Reason != "remote lifecycle or project change" {
		t.Fatalf("scope/lifecycle authority: %+v", issues)
	}
	task, err := b.local.GetTask(row.Project, imported.Local)
	checkBackend(t, err)
	if task.Phase != tracking.PhaseBacklog || task.Status != tracking.StatusQueued || task.OriginalReport != "Original report" {
		t.Fatalf("scope change altered workflow: %+v", task)
	}
	checkBackend(t, b.stageChanges(row, raw, delta{Token: "nothing-changed", Full: &active}))
}

func TestTodoistFlatNewChildUsesBoundParentIdentity(t *testing.T) {
	for _, test := range []struct {
		label      string
		providerID ResourceID
		result     string
	}{
		{"remote parent absent", "", "defer"}, {"bounded parent", "p-ID_opaque", "create"},
		{"long opaque parent", ResourceID(strings.Repeat("longID-", 11)), "gap"},
	} {
		t.Run(test.label, func(t *testing.T) {
			b, row, raw := backendFixture(t)
			var parentID tracking.TaskID
			if test.providerID == "" {
				parent, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Parent with no remote identity yet"})
				checkBackend(t, err)
				parentID = parent.ID
			} else {
				link := importFixtureTask(t, b, row, fixtureRemote(test.providerID, row.RemoteProject, "", false))
				parentID = link.Local
			}
			child, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Independent child", Labels: []string{"local-label"}})
			checkBackend(t, err)
			checkBackend(t, b.local.AttachTask(row.Project, child.ID, parentID))
			task, graph, checks, err := b.local.TodoistTaskSource(row.Project, child.ID)
			checkBackend(t, err)
			selected, err := b.exportTask(t.Context(), nil, row, raw, task, graph, taskBinding{}, checks)
			checkBackend(t, err)
			state, _, err := b.readConnection(row.Project)
			checkBackend(t, err)
			switch test.result {
			case "defer":
				if selected || state.Active != "" {
					t.Fatal("child created without parent identity")
				}
			case "gap":
				items, _, err := b.Issues(row.Project, "")
				checkBackend(t, err)
				if !selected || state.Active != "" || len(items) != 1 {
					t.Fatal("oversized managed ID was silently truncated or sent")
				}
			case "create":
				op, _, err := readRow[operation](b.db, row.journalNamespace(), state.Active)
				checkBackend(t, err)
				marker, err := b.parentLabel(row, parentID)
				checkBackend(t, err)
				if !selected || op.Task != child.ID || len(op.Entries) != 1 || strings.Contains(op.Entries[0].Wire, `"parent_id"`) ||
					!strings.Contains(op.Entries[0].Wire, marker) || !strings.Contains(op.Entries[0].Wire, "local-label") ||
					op.Position.ManagedParent != marker+"\x00" {
					t.Fatalf("flat child identity was not projected explicitly: %+v", op)
				}
			}
		})
	}
}

func TestTodoistOperationAndIssueInspectionPageBoundaries(t *testing.T) {
	b, row, _ := backendFixture(t)
	write := tracking.TodoistReplicaChange{}
	for i := 0; i < 22; i++ {
		id := fmt.Sprintf("item-%02d", i)
		write.Put(row.journalNamespace(), id, operation{ID: id, Generation: row.Generation, State: confirmed})
		write.Put(row.issueNamespace(), id, syncIssue{Issue: Issue{ID: id, Version: 1, Generation: row.Generation}})
	}
	checkBackend(t, b.commit(row, "fixture-inspection-history", write))
	p1, err := b.Operations(row.Project, "")
	checkBackend(t, err)
	p2, err := b.Operations(row.Project, p1.Next)
	checkBackend(t, err)
	i1, cursor, err := b.Issues(row.Project, "")
	checkBackend(t, err)
	i2, end, err := b.Issues(row.Project, cursor)
	checkBackend(t, err)
	if len(p1.Operations) != 20 || len(p2.Operations) != 2 || p2.Next != "" || len(i1) != 20 || len(i2) != 2 || end != "" ||
		p1.Operations[19].ID != i1[19].ID || p2.Operations[0].ID != i2[0].ID {
		t.Fatalf("inspection paging drifted: %+v %+v %s %s", p1, p2, cursor, end)
	}
	if err := b.Resolve(row.Project, "unknown", 1, "acknowledge"); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatal(err)
	}
	if err := b.Resolve(row.Project, "item-00", 1, "project-local"); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatal(err)
	}
	if err := b.Resolve(row.Project, "item-00", 0, "acknowledge"); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatal(err)
	}
	checkBackend(t, b.Resolve(row.Project, "item-00", 1, "acknowledge"))
	saveFault(t, b, row.issueNamespace(), "item-01", []byte(`{"invalid":true}`))
	if _, _, err := b.Issues(row.Project, ""); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	if err := b.Resolve(row.Project, "item-01", 1, "acknowledge"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
}

func TestTodoistReplicaRejectsInvalidCurrentSources(t *testing.T) {
	b, row, _ := backendFixture(t)
	owner := row.Project
	missingProject := project.ID(strings.Repeat("d", 64))
	missingTask := tracking.TaskID(strings.Repeat("e", 32))
	local, err := b.local.CreateTask(owner, tracking.NewTask{Title: "Local record"})
	checkBackend(t, err)
	draft := tracking.TaskDraft{Title: "Observed update", Priority: tracking.P2}
	for _, test := range []struct {
		owner        project.ID
		task, parent tracking.TaskID
		rev          uint64
		draft        tracking.TaskDraft
		want         error
	}{
		{owner, "", "", 0, tracking.TaskDraft{}, tracking.ErrInvalid},
		{missingProject, "", "", 0, draft, tracking.ErrNotFound},
		{owner, missingTask, "", 1, draft, tracking.ErrNotFound},
		{owner, local.ID, "", 7, draft, tracking.ErrConflict},
		{owner, "", missingTask, 0, draft, tracking.ErrNotFound},
	} {
		if _, _, err := b.local.PrepareTodoistTask(test.owner, test.task, test.rev, test.draft, test.parent, tracking.Task{Phase: tracking.PhaseBacklog, Status: tracking.StatusQueued}); !errors.Is(err, test.want) {
			t.Fatalf("invalid materialization accepted: %+v %v", test, err)
		}
	}
	if _, _, _, err := b.local.TodoistTaskSource(owner, missingTask); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatal(err)
	}
	if _, _, err := b.local.PrepareTodoistComment(owner, local.ID, tracking.CommentDraft{}); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatal(err)
	}
	if _, _, err := b.local.PrepareTodoistComment(owner, missingTask, tracking.CommentDraft{Body: "Known note", Provenance: tracking.Provenance{Source: tracking.SourceExternal}}); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatal(err)
	}
	if _, _, err := b.local.PrepareTodoistIssue(missingProject, "", "expected", "fixture issue"); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatal(err)
	}
	invalidClock := tracking.NewLocal(b.db, func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) })
	if _, _, err := invalidClock.PrepareTodoistIssue(owner, local.ID, "expected", "fixture issue"); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatal(err)
	}
	saveFault(t, b, "tracking.relationships", string(owner), []byte(`{"invalid":true}`))
	if _, _, _, err := b.local.TodoistTaskSource(owner, local.ID); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	if _, _, err := b.local.PrepareTodoistTask(owner, "", 0, draft, local.ID, tracking.Task{Phase: tracking.PhaseBacklog, Status: tracking.StatusQueued}); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	highest := []byte(fmt.Sprintf(`{"project_id":%q,"parents":{},"dependencies":{},"review_generations":{%q:18446744073709551615}}`, owner, local.ID))
	saveFault(t, b, "tracking.relationships", string(owner), highest)
	if _, _, err := b.local.PrepareTodoistTask(owner, "", 0, draft, local.ID, tracking.Task{Phase: tracking.PhaseBacklog, Status: tracking.StatusQueued}); !errors.Is(err, tracking.ErrConflict) {
		t.Fatal(err)
	}
}

func TestTodoistMappingRejectsUnprovenRemoteScope(t *testing.T) {
	for _, scenario := range []string{"wrong project", "remote missing", "corrupt journal", "invalid operation", "note owner missing", "note owner moved", "note response failed", "note not present", "aliased task"} {
		t.Run(scenario, func(t *testing.T) {
			b, row, raw := backendFixture(t)
			task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Awaiting identity"})
			checkBackend(t, err)
			op := operation{ID: newUUID(), Generation: row.Generation, Account: row.Account, Origin: row.Origin, RemoteProject: row.RemoteProject,
				Task: task.ID, FirstAttempt: b.now(), State: uncertain, Entries: []journalCommand{{Kind: taskCreateKind}}}
			if strings.HasPrefix(scenario, "note") {
				comment, err := b.local.AddComment(row.Project, task.ID, tracking.CommentDraft{Body: "Local comment"})
				checkBackend(t, err)
				op.Comment, op.Entries[0].Kind = comment.ID, commentCreateKind
				if scenario != "note owner missing" {
					reply := taskBinding{Local: task.ID, Remote: "note-owner"}
					write := tracking.TodoistReplicaChange{}
					checkBackend(t, b.bindIdentity(row, "task", string(task.ID), "note-owner", reply, nil, &write))
					checkBackend(t, b.commit(row, "fixture-note-owner", write))
				}
			}
			if scenario == "aliased task" {
				importFixtureTask(t, b, row, fixtureRemote("claimed", row.RemoteProject, "", false))
			}
			if scenario == "invalid operation" {
				op.State = pending
			}
			write := tracking.TodoistReplicaChange{}
			write.Put(row.journalNamespace(), op.ID, op)
			checkBackend(t, b.commit(row, "fixture-mapping-case", write))
			if scenario == "corrupt journal" {
				saveFault(t, b, row.journalNamespace(), op.ID, []byte(`{"invalid":true}`))
				if err := b.MapCreation(row.Project, row.Generation, op.ID, "claimed"); !errors.Is(err, store.ErrCorrupt) {
					t.Fatal(err)
				}
			}
			if err := b.MapCreation(row.Project, row.Generation, "not-an-operation", "claimed"); !errors.Is(err, tracking.ErrInvalid) {
				t.Fatal(err)
			}
			row.Mapping = &recoveryRequest{Operation: op.ID, Remote: "claimed"}
			client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/tasks/note-owner" {
					scope := row.RemoteProject
					if scenario == "note owner moved" {
						scope = "other-project"
					}
					_, _ = w.Write(fixtureRemote("note-owner", scope, "", false))
					return
				}
				switch scenario {
				case "remote missing":
					http.NotFound(w, r)
				case "note response failed":
					http.Error(w, "unavailable", 503)
				case "note not present":
					_, _ = fmt.Fprint(w, `{"results":[],"next_cursor":null}`)
				case "wrong project":
					_, _ = w.Write(fixtureRemote("claimed", "other-project", "", false))
				default:
					_, _ = w.Write(fixtureRemote("claimed", row.RemoteProject, "", false))
				}
			})
			err = b.mapCreation(t.Context(), client, row, raw)
			if scenario == "corrupt journal" {
				if !errors.Is(err, store.ErrCorrupt) {
					t.Fatal(err)
				}
				return
			}
			if scenario == "note owner missing" {
				if !errors.Is(err, store.ErrCorrupt) {
					t.Fatal(err)
				}
				return
			}
			if scenario == "remote missing" || scenario == "note response failed" {
				var provider *HTTPError
				if !errors.As(err, &provider) {
					t.Fatal(err)
				}
				return
			}
			checkBackend(t, err)
			rejected, _, err := b.readConnection(row.Project)
			checkBackend(t, err)
			if rejected.Problem != "mapping-conflict" || rejected.Mapping != nil {
				t.Fatalf("unproven mapping accepted: %+v", rejected)
			}
		})
	}
}

func TestTodoistReadableChangesDoNotSettleUnknownCreates(t *testing.T) {
	b, row, raw := backendFixture(t)
	binding := importFixtureTask(t, b, row, fixtureRemote("known-task", row.RemoteProject, "", false))
	write := tracking.TodoistReplicaChange{}
	op := operation{ID: newUUID(), Generation: row.Generation, Account: row.Account, Origin: row.Origin, RemoteProject: row.RemoteProject, State: uncertain}
	write.Put(row.journalNamespace(), op.ID, op)
	write.Put(row.unresolvedNamespace(), op.ID, row.Generation)
	checkBackend(t, b.commit(row, "fixture-missing-create-receipt", write))
	n := jsontext.Value(`{"id":"possibly-our-note","item_id":"known-task","content":"opaque body","is_deleted":false}`)
	noteInfo, err := identity(n)
	checkBackend(t, err)
	write, err = b.observeNote(row, noteInfo, n)
	checkBackend(t, err)
	checkBackend(t, b.commit(row, "quarantined-note", write))
	wire := fixtureRemote("possibly-our-task", row.RemoteProject, "", false)
	info, err := identity(wire)
	checkBackend(t, err)
	write, err = b.observeTask(row, info, wire)
	checkBackend(t, err)
	checkBackend(t, b.commit(row, "quarantined-task", write))
	row.Blocked = op.ID
	out, err := b.observeFencedOperation(t.Context(), nil, row, raw)
	checkBackend(t, err)
	if out {
		t.Fatal("absence settled an ambiguous creation")
	}
	checkBackend(t, b.export(t.Context(), nil, row, raw))
	status, err := b.Status(row.Project, "local")
	checkBackend(t, err)
	comments, err := b.local.ListComments(row.Project, binding.Local, tracking.PageRequest{})
	checkBackend(t, err)
	blocked, err := b.taskBlocked(row, binding.Local, true)
	checkBackend(t, err)
	if !blocked {
		t.Fatal("historical unresolved identity permits a new create")
	}
	if status.Sync != uncertain || len(comments.Items) != 0 {
		t.Fatalf("unknown resource duplicated: %+v %+v", status, comments)
	}
}

func TestTodoistCommentVersionsDoNotAliasOrPublish(t *testing.T) {
	b, row, raw := backendFixture(t)
	link := importFixtureTask(t, b, row, fixtureRemote("origin-task", row.RemoteProject, "", false))
	note := jsontext.Value(`{"id":"opaque-note","item_id":"origin-task","posted_uid":"author","content":"first version","is_deleted":false}`)
	for _, body := range []string{"first version", "second version"} {
		seen := changeFixtureTask(t, note, "content", body)
		id, err := identity(seen)
		checkBackend(t, err)
		write, err := b.observeNote(row, id, seen)
		checkBackend(t, err)
		checkBackend(t, b.commit(row, "fixture-comment-version", write))
	}
	bound, _, err := readRow[noteBinding](b.db, row.identityNamespace("note"), providerKey("", "opaque-note"))
	checkBackend(t, err)
	page, err := b.local.ListComments(row.Project, link.Local, tracking.PageRequest{})
	checkBackend(t, err)
	if bound.Body != "second version" || len(page.Items) != 2 {
		t.Fatalf("version not retained: %+v %+v", bound, page)
	}
	for _, note := range page.Items {
		if note.ID != bound.Local {
			alias, _, err := readRow[ResourceID](b.db, row.bindingNamespace("note"), string(note.ID))
			checkBackend(t, err)
			stable, _, err := readRow[tracking.CommentID](b.db, row.bindingNamespace("note-version"), string(note.ID))
			checkBackend(t, err)
			if alias != "" || stable != bound.Local {
				t.Fatal("history version acquired provider binding authority")
			}
		}
	}
	task, graph, checks, err := b.local.TodoistTaskSource(row.Project, link.Local)
	checkBackend(t, err)
	planned, err := b.exportNotes(row, raw, task, graph, link, checks)
	checkBackend(t, err)
	if planned {
		t.Fatal("provider note edit would be echoed as a new comment")
	}
}

func TestTodoistRebindShowsUnresolvedOlderCreation(t *testing.T) {
	b, row, raw := backendFixture(t)
	marker := tracking.TodoistReplicaChange{}
	marker.Put(row.unresolvedNamespace(), newUUID(), newUUID())
	checkBackend(t, b.commit(row, "older-generation-identity-fence", marker))
	checkBackend(t, b.finishScan(raw, row))
	status, err := b.Status(row.Project, "local")
	checkBackend(t, err)
	if status.Sync != uncertain || status.Problem != "unresolved-creation" {
		t.Fatalf("blocked binding reported synchronization success: %+v", status)
	}
}

func TestTodoistReconciliationHoldsCorruptIdentityAndContent(t *testing.T) {
	b, row, raw := backendFixture(t)
	full := false
	wire := fixtureRemote("subject", row.RemoteProject, "", false)
	link := importFixtureTask(t, b, row, wire)
	identified, err := identity(wire)
	checkBackend(t, err)
	boundKey := providerKey("", link.Remote)
	boundValue, err := b.db.Get(row.identityNamespace("task"), boundKey)
	checkBackend(t, err)
	saveFault(t, b, row.identityNamespace("task"), boundKey, []byte(`{"unrecognized":true}`))
	expect := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("wanted %v, got %v", want, err)
		}
	}
	_, err = b.observeTask(row, identified, wire)
	expect(err, store.ErrCorrupt)
	expect(b.stageChanges(row, raw, delta{Token: "other", Full: &full, Tasks: []jsontext.Value{changeFixtureTask(t, wire, "project_id", "foreign")}}), store.ErrCorrupt)
	note := jsontext.Value(`{"id":"new-note","item_id":"subject","content":"Scoped message","is_deleted":false}`)
	noteID, err := identity(note)
	checkBackend(t, err)
	_, err = b.observeNote(row, noteID, note)
	expect(err, store.ErrCorrupt)
	expect(b.stageChanges(row, raw, delta{Token: "other", Full: &full, Notes: []jsontext.Value{note}}), store.ErrCorrupt)
	var foreignChild Task
	checkBackend(t, foreignChild.UnmarshalJSON(fixtureRemote("new-native-child", row.RemoteProject, link.Remote, false)))
	_, err = b.intakeTask(row, foreignChild, draftOf(foreignChild), remotePosition(foreignChild), wire)
	expect(err, store.ErrCorrupt)
	saveFault(t, b, row.identityNamespace("task"), boundKey, boundValue)
	saveFault(t, b, row.identityNamespace("note"), providerKey("", noteID.ID), []byte(`{"unsupported":true}`))
	_, err = b.observeNote(row, noteID, note)
	expect(err, store.ErrCorrupt)
	deleted := jsontext.Value(`{"id":"new-note","is_deleted":true}`)
	expect(b.stageChanges(row, raw, delta{Token: "other", Full: &full, Notes: []jsontext.Value{deleted}}), store.ErrCorrupt)
	unknownDeleted, err := identity(deleted)
	checkBackend(t, err)
	unknownDeleted.ID = "other-deleted-note"
	_, err = b.observeNote(row, unknownDeleted, deleted)
	checkBackend(t, err)
	_, err = b.processRemote(row, changeRow{"task", jsontext.Value(`{}`)})
	expect(err, ErrProtocol)
	_, err = b.processRemote(row, changeRow{"unknown-kind", wire})
	expect(err, ErrProtocol)
	_, err = b.processRemote(row, changeRow{"project", jsontext.Value(`{"id":"remote-project","name":"Archived","is_deleted":false,"is_archived":true}`)})
	expect(err, GapBinding)
	_, err = b.processRemote(row, changeRow{"section", jsontext.Value(`{"id":"qa","name":"QA","project_id":"wrong-project","is_deleted":false,"is_archived":false}`)})
	expect(err, GapBinding)

	malformedLabels := changeFixtureTask(t, wire, "labels", []string{"repeat", "repeat"})
	_, err = b.observeTask(row, identified, malformedLabels)
	expect(err, tracking.ErrInvalid)
	emptyNote := jsontext.Value(`{"id":"space","item_id":"subject","content":" ","is_deleted":false}`)
	invalidNoteID, err := identity(emptyNote)
	checkBackend(t, err)
	_, err = b.observeNote(row, invalidNoteID, emptyNote)
	expect(err, tracking.ErrInvalid)

	unbound := jsontext.Value(`{"id":"pending-note","item_id":"unbound-owner","content":"Known-scoped but deferred","is_deleted":false}`)
	waiting, err := identity(unbound)
	checkBackend(t, err)
	write, err := b.observeNote(row, waiting, unbound)
	checkBackend(t, err)
	checkBackend(t, b.commit(row, "deferred-note", write))
	if rows, err := b.db.Scan(row.deferredNamespace(waiting.Item), "", 1); err != nil || len(rows) != 1 {
		t.Fatalf("valid waiting note lost: %+v %v", rows, err)
	}
}

func TestTodoistDeferredCommentRecoveryHandlesMissingMalformedAndPagedNotes(t *testing.T) {
	for _, part := range []string{"malformed ref", "cross-owner", "scope error", "missing", "corrupt record", "unrecognized kind", "corrupt notice", "read error"} {
		t.Run(part, func(t *testing.T) {
			b, row, raw := backendFixture(t)
			owner := importFixtureTask(t, b, row, fixtureRemote("owner", row.RemoteProject, "", false))
			record := changeRow{"note-owner", jsontext.Value(`{"id":"deferred-note","item_id":"owner","is_deleted":false}`)}
			write := tracking.TodoistReplicaChange{}
			entry := deferredChange{Change: record}
			switch part {
			case "malformed ref":
				entry.Change.Wire = jsontext.Value(`{}`)
			case "cross-owner":
				entry.Change.Wire = changeFixtureTask(t, entry.Change.Wire, "item_id", "cross-scope")
			case "corrupt notice":
				entry.Issue = "fixture-corrupt-notice"
				saveFault(t, b, row.issueNamespace(), entry.Issue, []byte(`{"unrecognized":true}`))
			case "unrecognized kind":
				entry.Change.Kind = "unsupported"
			}
			ns := row.deferredNamespace(owner.Remote)
			write.Put(ns, "test-entry", entry)
			checkBackend(t, b.commit(row, "deferred-fixture", write))
			if part == "corrupt record" {
				saveFault(t, b, ns, "test-entry", []byte(`{"invalid":true}`))
			}
			if part == "read error" {
				checkBackend(t, b.db.Close())
			}
			client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
				if part == "scope error" {
					http.Error(w, "unavailable", 503)
					return
				}
				if part == "corrupt notice" {
					_, _ = fmt.Fprint(w, `{"results":[{"id":"deferred-note","content":"Scoped message","posted_uid":"author","is_deleted":false}],"next_cursor":null}`)
					return
				}
				_, _ = fmt.Fprint(w, `{"results":[{"id":"different-note","content":"Another comment","is_deleted":false}],"next_cursor":null}`)
			})
			handled, err := b.reconcileDeferred(t.Context(), client, row, raw, owner)
			if part == "missing" {
				checkBackend(t, err)
				issues, _, err := b.Issues(row.Project, "")
				checkBackend(t, err)
				if !handled || len(issues) != 1 || !strings.Contains(issues[0].Reason, "comment unavailable") {
					t.Fatalf("absence silently discarded deferred reference: %+v", issues)
				}
			} else if handled || err == nil {
				t.Fatalf("invalid deferred row processed: %t %v", handled, err)
			}
		})
	}
}

func TestTodoistInvalidStoredScopeAndClockDoNotPublish(t *testing.T) {
	for _, fault := range []string{"invalid plan", "bad command", "no subject", "cancelled", "connection changed before fence", "stale receipt CAS", "receipt unreadable"} {
		t.Run(fault, func(t *testing.T) {
			b, row, raw := backendFixture(t)
			task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Tracked"})
			checkBackend(t, err)
			if fault == "invalid plan" {
				if err := b.plan(row, raw, operation{Task: task.ID}, nil, Command{}); !errors.Is(err, ErrInvalid) {
					t.Fatal(err)
				}
				return
			}
			checkBackend(t, b.export(t.Context(), nil, row, raw))
			row, raw, err = b.readConnection(row.Project)
			checkBackend(t, err)
			op, opRaw, err := readRow[operation](b.db, row.journalNamespace(), row.Active)
			checkBackend(t, err)
			ctx := t.Context()
			switch fault {
			case "bad command":
				op.Entries[0].Wire = "{}"
			case "no subject":
				op.Task = tracking.TaskID(strings.Repeat("c", 32))
			case "cancelled":
				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				ctx = cancelled
			case "connection changed before fence":
				fixed := b.now()
				calls := 0
				b.now = func() time.Time {
					calls++
					if calls == 1 {
						checkBackend(t, b.Request(row.Project, false))
					}
					return fixed
				}
			case "stale receipt CAS":
				opRaw = []byte(`"forged expected journal bytes"`)
				if err := b.finishOperation(row, op, opRaw, nil, nil); !errors.Is(err, tracking.ErrConflict) {
					t.Fatal(err)
				}
				return
			case "receipt unreadable":
				saveFault(t, b, connectionRecords, string(row.Project), []byte(`{"invalid":true}`))
				if err := b.finishOperation(row, op, opRaw, nil, nil); !errors.Is(err, store.ErrCorrupt) {
					t.Fatal(err)
				}
				return
			}
			if fault == "bad command" || fault == "no subject" {
				write := tracking.TodoistReplicaChange{}
				write.Put(row.journalNamespace(), op.ID, op)
				checkBackend(t, b.commit(row, "journal-corruption-fixture", write))
			}
			if err := b.dispatchOperation(ctx, nil, row, raw); err == nil {
				t.Fatal("bad dispatch reached provider")
			}
		})
	}
}

func TestTodoistExportPreservesIndependentNativeAndFlatPlacement(t *testing.T) {
	for _, scenario := range []string{"flat status and parent", "flat parent pending", "flat parent too long", "native inherited section", "remote completed", "provider error", "malformed task", "parent read error", "list error", "invalid phase mapping", "invalid tracked priority"} {
		t.Run(scenario, func(t *testing.T) {
			b, row, raw := backendFixture(t)
			parent := "parent-opaque"
			if scenario == "flat parent too long" {
				parent = strings.Repeat("parent", 20)
			}
			native := scenario == "native inherited section" || scenario == "parent read error"
			remoteParent := ResourceID("")
			if native {
				remoteParent = ResourceID(parent)
			}
			wire := fixtureRemote("existing-child", row.RemoteProject, remoteParent, scenario == "remote completed")
			if native {
				wire = changeFixtureTask(t, wire, "section_id", nil)
			}
			if scenario == "flat status and parent" {
				wire = changeFixtureTask(t, wire, "labels", []string{"other-label"})
			}
			var canonical tracking.TaskID
			if scenario == "flat parent pending" {
				task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Waiting for remote identity"})
				checkBackend(t, err)
				canonical = task.ID
			} else {
				link := importFixtureTask(t, b, row, fixtureRemote(ResourceID(parent), row.RemoteProject, "", false))
				canonical = link.Local
			}
			link := importFixtureTask(t, b, row, wire)
			task, err := b.local.GetTask(row.Project, link.Local)
			checkBackend(t, err)
			if !native {
				checkBackend(t, b.local.AttachTask(row.Project, task.ID, canonical))
				link.Managed = true
			}
			if scenario == "list error" || scenario == "invalid phase mapping" {
				task, err = b.local.TransitionTask(row.Project, task.ID, task.Revision, tracking.QueueShaping, tracking.PRRevision{})
				checkBackend(t, err)
			} else if scenario == "invalid tracked priority" {
				task.Priority = 10
			} else if scenario == "flat status and parent" {
				draft := localDraft(task)
				draft.Description, draft.Priority = "new description", tracking.P3
				task, err = b.local.UpdateTask(row.Project, task.ID, task.Revision, draft)
				checkBackend(t, err)
			}
			view, graph, checks, err := b.local.TodoistTaskSource(row.Project, task.ID)
			checkBackend(t, err)
			if scenario == "invalid tracked priority" {
				view.Priority = task.Priority
			}
			if scenario == "invalid phase mapping" {
				row.Sections[tracking.PhaseShaping] = "tmp-invalid-section"
			}
			client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/tasks/existing-child":
					if scenario == "provider error" {
						http.Error(w, "unavailable", 503)
						return
					}
					if scenario == "malformed task" {
						_, _ = fmt.Fprint(w, `{"id":"existing-child"}`)
						return
					}
					_, _ = w.Write(wire)
				case "/api/v1/tasks/" + parent:
					if scenario == "parent read error" {
						http.NotFound(w, r)
						return
					}
					_, _ = w.Write(fixtureRemote(ResourceID(parent), row.RemoteProject, "", false))
				case "/api/v1/tasks":
					if scenario == "list error" {
						http.Error(w, "unavailable", 503)
						return
					}
					_, _ = fmt.Fprint(w, `{"results":[],"next_cursor":null}`)
				default:
					t.Error("only preflight reads were authorized")
					http.NotFound(w, r)
				}
			})
			selected, err := b.exportTask(t.Context(), client, row, raw, view, graph, link, checks)
			switch scenario {
			case "provider error", "parent read error", "list error", "malformed task", "invalid phase mapping", "invalid tracked priority":
				if err == nil || selected {
					t.Fatalf("failed provider projection advanced: %t %v", selected, err)
				}
			case "native inherited section", "flat parent pending":
				if err != nil || selected {
					t.Fatalf("unnecessary write planned: %t %v", selected, err)
				}
			case "remote completed", "flat parent too long":
				checkBackend(t, err)
				if !selected {
					t.Fatal("unsupported state was not recorded")
				}
			default:
				checkBackend(t, err)
				after, _, err := b.readConnection(row.Project)
				checkBackend(t, err)
				op, _, err := readRow[operation](b.db, row.journalNamespace(), after.Active)
				checkBackend(t, err)
				if len(op.Entries) != 1 || !strings.Contains(op.Entries[0].Wire, "shipit-parent-v1-") ||
					!strings.Contains(op.Entries[0].Wire, "other-label") || !strings.Contains(op.Entries[0].Wire, "shipit-status-v1-queued") ||
					!strings.Contains(op.Entries[0].Wire, "new description") {
					t.Fatalf("managed projection did not preserve user label and content: %+v", op)
				}
			}
		})
	}
}

func TestTodoistKnownRejectedCommandsRequireRetry(t *testing.T) {
	b, row, raw := backendFixture(t)
	_, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Rejected creation"})
	checkBackend(t, err)
	checkBackend(t, b.export(t.Context(), nil, row, raw))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	op, _, err := readRow[operation](b.db, row.journalNamespace(), row.Active)
	checkBackend(t, err)
	var calls atomic.Int32
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_, _ = fmt.Fprintf(w, `{"sync_status":{%q:{"error_code":42,"http_code":400,"error":"known rejection"}}}`, op.Entries[0].UUID)
			return
		}
		_, _ = fmt.Fprintf(w, `{"sync_status":{%q:"ok"},"temp_id_mapping":{%q:"confirmed-retry"}}`, op.Entries[0].UUID, op.Entries[0].Temp)
	})
	checkBackend(t, b.dispatchOperation(t.Context(), client, row, raw))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	checkBackend(t, b.dispatchOperation(t.Context(), client, row, raw))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if calls.Load() != 1 || row.Blocked != op.ID || row.Active != "" || row.State != failed {
		t.Fatalf("permanent rejection replayed: %+v", row)
	}
	checkBackend(t, b.Request(row.Project, true))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if row.Active != op.ID || row.Blocked != "" || !row.Retry {
		t.Fatalf("manual retry not armed: %+v", row)
	}
	checkBackend(t, b.dispatchOperation(t.Context(), client, row, raw))
	current, _, err := readRow[operation](b.db, row.journalNamespace(), op.ID)
	checkBackend(t, err)
	if calls.Load() != 2 || current.State != confirmed || current.Attempts != 2 || current.Entries[0].UUID != op.Entries[0].UUID {
		t.Fatalf("manual retry changed durable intent: %+v", current)
	}
	saveFault(t, b, row.journalNamespace(), op.ID, []byte(`{"unrecognized":true}`))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	row.Blocked = op.ID
	checkBackend(t, b.saveConnection(raw, row, "fixture-corrupt-blocked"))
	if err := b.Request(row.Project, true); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
}

func TestTodoistCorruptPendingScopeAndProjectIndexFailClosed(t *testing.T) {
	b, row, raw := backendFixture(t)
	full := false
	wire := fixtureRemote("faulted", row.RemoteProject, "", false)
	checkBackend(t, b.stageChanges(row, raw, delta{Token: "durable-token", Full: &full, Tasks: []jsontext.Value{wire}}))
	row, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	key := pendingKey(row.Pending, 0)
	saveFault(t, b, row.pendingNamespace(), key, []byte(`{"unsupported":true}`))
	if err := b.applyPending(row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	write := tracking.TodoistReplicaChange{}
	write.Put(row.pendingNamespace(), key, changeRow{"task", wire})
	checkBackend(t, b.commit(row, "fixture-recover-shape", write))
	saveFault(t, b, row.identityNamespace("task"), providerKey("", "faulted"), []byte(`{"bad":true}`))
	if err := b.applyPending(row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	key = providerKey(row.Origin, row.RemoteProject)
	saveFault(t, b, projectOwners, key, []byte(`{"bad":true}`))
	c := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects/remote-project":
			_, _ = fmt.Fprint(w, `{"id":"remote-project","name":"Fixture","is_deleted":false,"is_archived":false}`)
		case "/api/v1/sections":
			rows := make([]map[string]any, 0, len(row.Sections))
			for phase, id := range row.Sections {
				rows = append(rows, map[string]any{"id": id, "name": PhaseSectionName(phase), "project_id": row.RemoteProject, "is_deleted": false, "is_archived": false})
			}
			if err := jsonv1.NewEncoder(w).Encode(map[string]any{"results": rows, "next_cursor": nil}); err != nil {
				t.Error(err)
			}
		default:
			http.NotFound(w, r)
		}
	})
	if err := b.setup(t.Context(), c, row, raw, row.Account); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	row.Invalid = true
	missing := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	if err := b.recheckBinding(t.Context(), missing, row, raw); err == nil {
		t.Fatal("unknown remote mapping marked ready")
	}
	row.Invalid, row.Pending, row.Reading = false, "", true
	if err := b.reconcile(t.Context(), missing, row, raw); err == nil {
		t.Fatal("unavailable read advanced cursor")
	}
}

func TestTodoistIssueStorePreservesOriginalAndRejectsStaleObservation(t *testing.T) {
	b, row, _ := backendFixture(t)
	wire := fixtureRemote("issue-source", row.RemoteProject, "", false)
	link := importFixtureTask(t, b, row, wire)
	first, err := b.local.GetTask(row.Project, link.Local)
	checkBackend(t, err)
	draft := localDraft(first)
	draft.Title = "Local version"
	task, err := b.local.UpdateTask(row.Project, first.ID, first.Revision, draft)
	checkBackend(t, err)
	info, err := identity(wire)
	checkBackend(t, err)
	remote := changeFixtureTask(t, wire, "content", "Remote version")
	write, err := b.observeTask(row, info, remote)
	checkBackend(t, err)
	checkBackend(t, b.commit(row, "fixture-conflict", write))
	repeated, err := b.observeTask(row, info, remote)
	checkBackend(t, err)
	checkBackend(t, b.commit(row, "same-observation", repeated))
	issues, _, err := b.Issues(row.Project, "")
	checkBackend(t, err)
	if len(issues) != 1 || issues[0].Version != 1 {
		t.Fatalf("same change recorded new conflict versions: %+v", issues)
	}
	issue, _, err := readRow[syncIssue](b.db, row.issueNamespace(), issues[0].ID)
	checkBackend(t, err)
	write = tracking.TodoistReplicaChange{}
	stableBound, _, err := b.taskByLocal(row, link.Local)
	checkBackend(t, err)
	withoutLatest := stableBound
	withoutLatest.Latest = wire
	write.Put(row.identityNamespace("task"), providerKey("", link.Remote), withoutLatest)
	checkBackend(t, b.commit(row, "fixture-new-provider-observation", write))
	if err := b.Resolve(row.Project, issue.ID, issue.Version, "adopt-content"); !errors.Is(err, tracking.ErrConflict) {
		t.Fatal(err)
	}
	write = tracking.TodoistReplicaChange{}
	invalid := changeFixtureTask(t, remote, "content", " ")
	stableBound.Latest = invalid
	issue.Observation = invalid
	write.Put(row.identityNamespace("task"), providerKey("", link.Remote), stableBound)
	write.Put(row.issueNamespace(), issue.ID, issue)
	checkBackend(t, b.commit(row, "fixture-invalid-local-content", write))
	if err := b.Resolve(row.Project, issue.ID, issue.Version, "adopt-content"); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatal(err)
	}
	saveFault(t, b, row.bindingNamespace("task"), string(task.ID), []byte(`{}`))
	if err := b.Resolve(row.Project, issue.ID, issue.Version, "project-local"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}

	tooLong := strings.Repeat("x", 32769)
	if _, _, err := b.Issues(row.Project, tooLong); !errors.Is(err, store.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := b.Operations(row.Project, tooLong); !errors.Is(err, store.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := b.Operations(project.ID(strings.Repeat("a", 64)), ""); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatal(err)
	}
	write = tracking.TodoistReplicaChange{}
	issue.Version = math.MaxUint64
	write.Put(row.issueNamespace(), issue.ID, issue)
	checkBackend(t, b.commit(row, "fixture-max-issue-version", write))
	newRevision := issue
	newRevision.TaskRevision++
	if err := b.recordIssue(row, newRevision, &tracking.TodoistReplicaChange{}); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	saveFault(t, b, row.issueNamespace(), issue.ID, []byte(`{"unrecognized":true}`))
	if _, err := b.taskBlocked(row, task.ID, false); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	if err := b.recordIssue(row, newRevision, &tracking.TodoistReplicaChange{}); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	if _, err := b.observeTask(row, info, remote); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}

	unknown := tracking.TaskID(strings.Repeat("e", 32))
	write = tracking.TodoistReplicaChange{}
	if err := b.notice(row, unknown, "missing-subject", "scope error", &write); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatal(err)
	}
	if err := b.markTaskGap(row, nil, tracking.Task{ID: unknown}, link, "missing task", nil); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatal(err)
	}
	if err := b.taskIssue(row, unknown, link.Remote, "missing task", remote, &write); !errors.Is(err, tracking.ErrNotFound) {
		t.Fatal(err)
	}
	write = tracking.TodoistReplicaChange{}
	issue.Version = 1
	write.Put(row.issueNamespace(), issue.ID, issue)
	checkBackend(t, b.commit(row, "fixture-restore-current-issue", write))
	saveFault(t, b, "tracking.tasks."+string(row.Project), string(task.ID), []byte(`{"invalid":true}`))
	if err := b.Resolve(row.Project, issue.ID, issue.Version, "project-local"); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	if _, err := b.observeTask(row, info, remote); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
}

func TestTodoistOutboundRangeAndStorageFailures(t *testing.T) {
	b, row, raw := backendFixture(t)
	checkBackend(t, b.export(t.Context(), nil, row, raw))
	row, raw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	row.ScanCursor = startScan
	wire := fixtureRemote("scan-subject", row.RemoteProject, "", false)
	link := importFixtureTask(t, b, row, wire)
	task, graph, checks, err := b.local.TodoistTaskSource(row.Project, link.Local)
	checkBackend(t, err)
	saveFault(t, b, "tracking.relationships", string(row.Project), []byte(`{"wrong":true}`))
	if err := b.export(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	saveFault(t, b, "tracking.relationships", string(row.Project), []byte(fmt.Sprintf(`{"project_id":%q,"parents":{},"dependencies":{}}`, row.Project)))
	ns := row.bindingNamespace("task")
	saveFault(t, b, ns, string(task.ID), []byte(`{}`))
	if err := b.export(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	if _, err := b.exportTask(t.Context(), nil, row, raw, task, tracking.TaskRelationships{ParentID: task.ID}, taskBinding{}, checks); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	saveFault(t, b, ns, string(task.ID), []byte(`"scan-subject"`))
	deferredKey := row.deferredNamespace(link.Remote)
	saveFault(t, b, deferredKey, "invalid", []byte(`{"unknown":true}`))
	if err := b.export(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	checkBackend(t, b.db.Write([]store.Change{{Namespace: deferredKey, Key: "invalid", Delete: true}}, []store.NewEvent{{Namespace: "fixture"}}))
	var notes []tracking.Comment
	for i := 0; i < 11; i++ {
		comment, err := b.local.AddComment(row.Project, task.ID, tracking.CommentDraft{Body: fmt.Sprintf("Note %d", i)})
		checkBackend(t, err)
		notes = append(notes, comment)
	}
	noteNS := row.bindingNamespace("note")
	initialPage, err := b.local.ListComments(row.Project, task.ID, tracking.PageRequest{Limit: 1})
	checkBackend(t, err)
	saveFault(t, b, noteNS, string(initialPage.Items[0].ID), []byte(`{}`))
	if err := b.export(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	row.CommentCursor = "invalid-local-cursor"
	if _, err := b.exportNotes(row, raw, task, graph, link, checks); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatal(err)
	}
	row.CommentCursor = ""
	write := tracking.TodoistReplicaChange{}
	for _, note := range notes {
		write.Put(noteNS, string(note.ID), ResourceID("fixture."+string(note.ID)))
	}
	checkBackend(t, b.commit(row, "bound-notes-fixture", write))
	result, err := b.exportNotes(row, raw, task, graph, link, checks)
	checkBackend(t, err)
	after, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if !result || after.CommentCursor == "" {
		t.Fatalf("comment scan did not retain next page: %+v", after)
	}
	firstPage, err := b.local.ListComments(row.Project, task.ID, tracking.PageRequest{Limit: 1})
	checkBackend(t, err)
	firstNote := firstPage.Items[0].ID
	saveFault(t, b, noteNS, string(firstNote), []byte(`""`))
	saveFault(t, b, row.bindingNamespace("note-version"), string(firstNote), []byte(`{}`))
	if _, err := b.exportNotes(row, raw, task, graph, link, checks); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	saveFault(t, b, row.bindingNamespace("note-version"), string(firstNote), []byte(`""`))
	if _, err := b.exportNotes(row, raw, task, graph, taskBinding{Remote: "tmp-placeholder"}, checks); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	invalidTask := task
	invalidTask.Title = ""
	if _, err := b.exportTask(t.Context(), nil, row, raw, invalidTask, graph, taskBinding{}, checks); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
}

func TestTodoistAccountAndMalformedObservationBoundaries(t *testing.T) {
	b, row, raw := backendFixture(t)
	emptyAccount := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, `{"user":{}}`) })
	if _, err := emptyAccount.Account(t.Context()); !errors.Is(err, ErrProtocol) {
		t.Fatal(err)
	}
	badSections := row.Setup
	badSections.Sections[tracking.PhaseQA] = badSections.Sections[tracking.PhaseBuild]
	if badSections.valid() {
		t.Fatal("aliased section IDs were deemed valid")
	}
	wire := fixtureRemote("observed-child", row.RemoteProject, "", false)
	link := importFixtureTask(t, b, row, wire)
	before, err := b.local.GetTask(row.Project, link.Local)
	checkBackend(t, err)
	draft := localDraft(before)
	draft.Labels = []string{"shipit-parent-reserved-manual", "local-user-label"}
	updated, err := b.local.UpdateTask(row.Project, before.ID, before.Revision, draft)
	checkBackend(t, err)
	remote := changeFixtureTask(t, wire, "labels", []string{"different-remote-label", "shipit-status-v1-queued", "shipit-parent-v1-parent"})
	info, err := identity(wire)
	checkBackend(t, err)
	write, err := b.observeTask(row, info, remote)
	checkBackend(t, err)
	checkBackend(t, b.commit(row, "remote-label-competition", write))
	issues, _, err := b.Issues(row.Project, "")
	checkBackend(t, err)
	if len(issues) != 2 {
		t.Fatalf("label content or managed hierarchy conflict suppressed: %+v", issues)
	}
	current, _, err := readRow[taskBinding](b.db, row.identityNamespace("task"), providerKey("", link.Remote))
	checkBackend(t, err)
	issue, _, err := readRow[syncIssue](b.db, row.issueNamespace(), string(link.Local)+"."+providerKey(row.Generation, ResourceID(conflictContent)))
	checkBackend(t, err)
	accept := changeFixtureTask(t, current.Latest, "labels", []string{"remote-user-label", "shipit-status-v1-queued"})
	current.Latest, issue.Observation = accept, accept
	write = tracking.TodoistReplicaChange{}
	write.Put(row.identityNamespace("task"), providerKey("", link.Remote), current)
	write.Put(row.issueNamespace(), issue.ID, issue)
	checkBackend(t, b.commit(row, "fixture-new-label-observation", write))
	checkBackend(t, b.Resolve(row.Project, issue.ID, issue.Version, "adopt-content"))
	after, err := b.local.GetTask(row.Project, link.Local)
	checkBackend(t, err)
	if after.Revision != updated.Revision+1 || !slices.Equal(after.Labels, []string{"remote-user-label", "shipit-parent-reserved-manual"}) {
		t.Fatalf("local reserved text was lost or became workflow authority: %+v", after)
	}
	_ = raw
}

func TestTodoistUncertainOperationSourceAndReceiptCorruption(t *testing.T) {
	b, row, raw := backendFixture(t)
	task, err := b.local.CreateTask(row.Project, tracking.NewTask{Title: "Source before uncertain send"})
	checkBackend(t, err)
	checkBackend(t, b.export(t.Context(), nil, row, raw))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	op, _, err := readRow[operation](b.db, row.journalNamespace(), row.Active)
	checkBackend(t, err)
	op.FirstAttempt, op.State, op.Attempts = b.now(), uncertain, 1
	write := tracking.TodoistReplicaChange{}
	write.Put(row.journalNamespace(), op.ID, op)
	checkBackend(t, b.commit(row, "fixture-unknown-receipt", write))
	_, err = b.local.UpdateTask(row.Project, task.ID, task.Revision, tracking.TaskDraft{Title: "Revised local source", Priority: tracking.P4})
	checkBackend(t, err)
	checkBackend(t, b.dispatchOperation(t.Context(), nil, row, raw))
	fenced, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if fenced.Blocked != op.ID || fenced.Problem != "source-changed" {
		t.Fatalf("obsolete source remained sendable: %+v", fenced)
	}

	noticeKey := "notice." + providerKey(op.Generation, ResourceID(op.ID))
	saveFault(t, b, row.issueNamespace(), noticeKey, []byte(`{"unknown":true}`))
	_, before, err := readRow[operation](b.db, row.journalNamespace(), op.ID)
	checkBackend(t, err)
	if err := b.fenceOperation(row, raw, op, before, false, ""); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	if err := b.commitRecovery(row, raw, op, before, tracking.TodoistReplicaChange{}); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	fenced, nowRaw, err := b.readConnection(row.Project)
	checkBackend(t, err)
	fenced.Active = op.ID
	checkBackend(t, b.saveConnection(nowRaw, fenced, "fixture-resumed-with-damaged-issue"))
	if err := b.finishOperation(row, op, before, nil, nil); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	receipt := CommandResult{UUID: op.Entries[0].UUID, TempID: op.Entries[0].Temp, Outcome: Succeeded, ResourceID: "known-mapping"}
	if err := b.finishOperation(row, op, before, []CommandResult{receipt}, nil); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	binding, _, err := b.taskByLocal(row, task.ID)
	checkBackend(t, err)
	if binding.Remote != "" {
		t.Fatal("receipt partially committed through a corrupt local transaction")
	}

	edit := op
	edit.Entries = []journalCommand{{UUID: op.Entries[0].UUID, Type: "item_update"}}
	if err := b.persistOperation(row, edit, before, nil, nil); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	saveFault(t, b, row.bindingNamespace("task"), string(task.ID), []byte(`{"bad":true}`))
	if err := b.acceptProjectedReceipt(row, edit, nil, &tracking.TodoistReplicaChange{}); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	noteOp := op
	noteOp.Comment = tracking.CommentID(strings.Repeat("c", 32))
	noteOp.Entries[0].Kind = commentCreateKind
	if err := b.persistOperation(row, noteOp, before, []CommandResult{receipt}, nil); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	write = tracking.TodoistReplicaChange{}
	write.Put(row.journalNamespace(), op.ID, noteOp)
	checkBackend(t, b.commit(row, "fixture-note-op-broken-owner", write))
	row.Mapping = &recoveryRequest{Operation: noteOp.ID, Remote: "scoped-note"}
	if err := b.mapCreation(t.Context(), nil, row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	write = tracking.TodoistReplicaChange{}
	write.Put(row.journalNamespace(), op.ID, op)
	checkBackend(t, b.commit(row, "fixture-task-op-broken-forward-link", write))
	row.Mapping = &recoveryRequest{Operation: op.ID, Remote: "known-mapping"}
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(fixtureRemote("known-mapping", row.RemoteProject, "", false))
	})
	if err := b.mapCreation(t.Context(), client, row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
}

func TestTodoistReconciliationCorruptConflictDoesNotAdvanceStagedChange(t *testing.T) {
	b, row, raw := backendFixture(t)
	wire := fixtureRemote("conflict-subject", row.RemoteProject, "", false)
	link := importFixtureTask(t, b, row, wire)
	local, err := b.local.GetTask(row.Project, link.Local)
	checkBackend(t, err)
	draft := localDraft(local)
	draft.Title = "Local conflict"
	_, err = b.local.UpdateTask(row.Project, local.ID, local.Revision, draft)
	checkBackend(t, err)
	info, err := identity(wire)
	checkBackend(t, err)
	conflicts := []struct {
		reason string
		remote jsontext.Value
	}{
		{conflictWorkflow, changeFixtureTask(t, wire, "section_id", "ship")},
		{conflictContent, changeFixtureTask(t, wire, "content", "Remote conflict")},
	}
	for _, s := range conflicts {
		key := string(link.Local) + "." + providerKey(row.Generation, ResourceID(s.reason))
		saveFault(t, b, row.issueNamespace(), key, []byte(`{"unrecognized":true}`))
		if _, err := b.observeTask(row, info, s.remote); !errors.Is(err, store.ErrCorrupt) {
			t.Fatal(err)
		}
	}
	if _, err := b.observeTask(row, info, wire); !errors.Is(err, store.ErrCorrupt) {
		t.Fatalf("workflow restoration ignored a corrupt issue: %v", err)
	}
	active := false
	invalid := changeRow{"task", jsontext.Value(`{"id":"missing-content","project_id":"remote-project","is_deleted":false}`)}
	key := quarantineID(row, invalid)
	saveFault(t, b, row.issueNamespace(), key, []byte(`{"malformed":true}`))
	checkBackend(t, b.stageChanges(row, raw, delta{Token: "held-staged-cursor", Full: &active, Tasks: []jsontext.Value{invalid.Wire}}))
	row, raw, err = b.readConnection(row.Project)
	checkBackend(t, err)
	if err := b.applyPending(row, raw); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	after, _, err := b.readConnection(row.Project)
	checkBackend(t, err)
	if after.Pending == "" || after.Token != "held-staged-cursor" {
		t.Fatal("invalid row was silently discarded")
	}

	waiting := changeRow{"note-owner", jsontext.Value(`{"id":"late-note","item_id":"conflict-subject","is_deleted":false}`)}
	saveFault(t, b, row.issueNamespace(), quarantineID(row, waiting), []byte(`{"malformed":true}`))
	write := tracking.TodoistReplicaChange{}
	if err := b.deferChange(row, link.Remote, "late-note", waiting, "scoped waiting", &write); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
	write.Put(row.deferredNamespace(link.Remote), "late-note", deferredChange{Change: waiting})
	checkBackend(t, b.commit(row, "fixture-unknown-note-scope", write))
	empty := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"results":[],"next_cursor":null}`)
	})
	if _, err := b.reconcileDeferred(t.Context(), empty, row, raw, link); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}

	tombstone := jsontext.Value(`{"id":"unbound-task","is_deleted":true}`)
	tomb, err := identity(tombstone)
	checkBackend(t, err)
	write, err = b.observeTask(row, tomb, tombstone)
	checkBackend(t, err)
	if len(write.Changes) != 0 {
		t.Fatal("unknown tombstone fabricated identity")
	}
	invalidTitle := changeFixtureTask(t, fixtureRemote("invalid-new", row.RemoteProject, "", false), "content", " ")
	invalidInfo, err := identity(invalidTitle)
	checkBackend(t, err)
	if _, err := b.observeTask(row, invalidInfo, invalidTitle); !errors.Is(err, tracking.ErrInvalid) {
		t.Fatal(err)
	}
}

func TestTodoistTerminalAccessFaultsDoNotAlterState(t *testing.T) {
	t.Run("clock", func(t *testing.T) {
		b, row, raw := backendFixture(t)
		wire := fixtureRemote("clock-subject", row.RemoteProject, "", false)
		link := importFixtureTask(t, b, row, wire)
		before, err := b.local.GetTask(row.Project, link.Local)
		checkBackend(t, err)
		draft := localDraft(before)
		draft.Title = "Changed local title"
		current, err := b.local.UpdateTask(row.Project, before.ID, before.Revision, draft)
		checkBackend(t, err)
		badRemote := changeFixtureTask(t, wire, "labels", []string{"duplicate", "duplicate"})
		client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(badRemote) })
		_, graph, checks, err := b.local.TodoistTaskSource(row.Project, current.ID)
		checkBackend(t, err)
		if _, err := b.exportTask(t.Context(), client, row, raw, current, graph, link, checks); !errors.Is(err, tracking.ErrInvalid) {
			t.Fatal(err)
		}

		id, err := identity(wire)
		checkBackend(t, err)
		remote := changeFixtureTask(t, wire, "content", "Remote conflict")
		write, err := b.observeTask(row, id, remote)
		checkBackend(t, err)
		checkBackend(t, b.commit(row, "fixture-clock-conflict", write))
		issues, _, err := b.Issues(row.Project, "")
		checkBackend(t, err)
		_, err = b.local.UpdateTask(row.Project, current.ID, current.Revision, tracking.TaskDraft{Title: "Newer source", Priority: tracking.P4})
		checkBackend(t, err)
		b.now = func() time.Time { return time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) }
		if err := b.Resolve(row.Project, issues[0].ID, issues[0].Version, "project-local"); err == nil {
			t.Fatal("bad clock accepted stale issue decision")
		}
		b.client = func(context.Context, string) (*Client, error) { return nil, ErrCredential }
		if _, err := b.Sweep(t.Context(), ""); err == nil {
			t.Fatal("bad clock did not report durable sync failure")
		}
	})
	t.Run("closed store", func(t *testing.T) {
		b, row, raw := backendFixture(t)
		wire := fixtureRemote("closed-scope", row.RemoteProject, "", false)
		var task Task
		checkBackend(t, task.UnmarshalJSON(wire))
		id, err := identity(wire)
		checkBackend(t, err)
		checkBackend(t, b.db.Close())
		if _, err := b.intakeTask(row, task, draftOf(task), remotePosition(task), wire); !errors.Is(err, store.ErrClosed) {
			t.Fatal(err)
		}
		if _, err := b.observeNote(row, id, wire); !errors.Is(err, store.ErrClosed) {
			t.Fatal(err)
		}
		if err := b.finishScan(raw, row); !errors.Is(err, store.ErrClosed) {
			t.Fatal(err)
		}
		if _, err := b.exportNotes(row, raw, tracking.Task{}, tracking.TaskRelationships{}, taskBinding{}, nil); !errors.Is(err, store.ErrClosed) {
			t.Fatal(err)
		}
	})
}

func TestTodoistPrewriteRetriesCurrentAcknowledgedFields(t *testing.T) {
	b, row, _ := backendFixture(t)
	wire := fixtureRemote("retry-subject", row.RemoteProject, "", false)
	link := importFixtureTask(t, b, row, wire)
	op := operation{Task: link.Local, Before: &writeObservation{Task: link.Remote}, Attempts: 2}
	client := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(wire) })
	missing := backendProvider(t, func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	if _, err := b.verifyWrite(t.Context(), missing, row, op, nil); err == nil {
		t.Fatal("unknown current provider state allowed retry")
	}
	if ok, err := b.verifyWrite(t.Context(), client, row, op, nil); !ok || err != nil {
		t.Fatalf("acknowledged baseline was ignored: %t %v", ok, err)
	}
	if ok, err := b.creationReceipt(row, op, "another-forward-identity", &tracking.TodoistReplicaChange{}); ok || err != nil {
		t.Fatalf("forward alias bound: %t %v", ok, err)
	}
	saveFault(t, b, row.bindingNamespace("task"), string(link.Local), []byte(`{}`))
	if _, err := b.verifyWrite(t.Context(), client, row, op, nil); !errors.Is(err, store.ErrCorrupt) {
		t.Fatal(err)
	}
}

func TestTodoistCommentCannotEscapeVerifiedProject(t *testing.T) {
	for _, scenario := range []string{"observed project move", "move after preparing", "owner unavailable", "corrupt scope notice", "valid owner"} {
		t.Run(scenario, func(t *testing.T) {
			b, row, raw := backendFixture(t)
			wire := fixtureRemote("note-target", row.RemoteProject, "", false)
			link := importFixtureTask(t, b, row, wire)
			comment, err := b.local.AddComment(row.Project, link.Local, tracking.CommentDraft{Body: "Synthetic confidential note"})
			checkBackend(t, err)
			moved := changeFixtureTask(t, wire, "project_id", "another-project")
			if scenario == "observed project move" {
				id, err := identity(moved)
				checkBackend(t, err)
				write, err := b.observeTask(row, id, moved)
				checkBackend(t, err)
				checkBackend(t, b.commit(row, "fixture-observed-project-move", write))
			}
			checkBackend(t, b.export(t.Context(), nil, row, raw))
			row, raw, err = b.readConnection(row.Project)
			checkBackend(t, err)
			if scenario == "observed project move" {
				if row.Active != "" {
					t.Fatal("comment was journaled for an already-known move out of the bound project")
				}
				return
			}
			if row.Active == "" {
				t.Fatal("expected durable pending comment operation")
			}
			op, _, err := readRow[operation](b.db, row.journalNamespace(), row.Active)
			checkBackend(t, err)
			var posts atomic.Int32
			c := backendProvider(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case "GET":
					if scenario == "owner unavailable" {
						http.NotFound(w, r)
						return
					}
					if scenario == "move after preparing" || scenario == "corrupt scope notice" {
						_, _ = w.Write(moved)
						return
					}
					_, _ = w.Write(wire)
				case "POST":
					posts.Add(1)
					_, _ = fmt.Fprintf(w, `{"sync_status":{%q:"ok"},"temp_id_mapping":{%q:"confirmed-note"}}`, op.Entries[0].UUID, op.Entries[0].Temp)
				default:
					t.Error("unexpected provider method")
				}
			})
			if scenario == "corrupt scope notice" {
				key := string(link.Local) + "." + providerKey(row.Generation, "remote lifecycle or project change")
				saveFault(t, b, row.issueNamespace(), key, []byte(`{"bad":true}`))
			}
			err = b.dispatchOperation(t.Context(), c, row, raw)
			if scenario == "owner unavailable" || scenario == "corrupt scope notice" {
				if err == nil || posts.Load() != 0 {
					t.Fatalf("unknown owner still received writes: %v %d", err, posts.Load())
				}
				return
			}
			checkBackend(t, err)
			binding, _, err := readRow[ResourceID](b.db, row.bindingNamespace("note"), string(comment.ID))
			checkBackend(t, err)
			if scenario == "move after preparing" {
				if posts.Load() != 0 || binding != "" {
					t.Fatalf("moved owner received a local comment: writes=%d binding=%s", posts.Load(), binding)
				}
			} else if posts.Load() != 1 || binding != "confirmed-note" {
				t.Fatalf("valid project-scoped owner did not receive the journaled comment: writes=%d binding=%s", posts.Load(), binding)
			}
		})
	}
}

func TestTodoistCorruptDeferredChildDoesNotSkipItsNewerLifecycle(t *testing.T) {
	for _, scenario := range []string{"invalid index", "missing snapshot", "invalid snapshot", "invalid issue"} {
		t.Run(scenario, func(t *testing.T) {
			b, row, _ := backendFixture(t)
			child := fixtureRemote("child", row.RemoteProject, "parent", false)
			commitTaskDelta(t, b, row.Project, child)
			key := providerKey("", "child")
			ns := row.deferredNamespace("parent")
			row, raw, err := b.readConnection(row.Project)
			checkBackend(t, err)
			tombstone := delta{Token: "tombstone", Tasks: []jsontext.Value{jsontext.Value(`{"id":"child","is_deleted":true}`)}}
			if scenario == "invalid index" {
				saveFault(t, b, row.deferredTaskIndex(), key, []byte(`{}`))
				if err := b.stageChanges(row, raw, tombstone); !errors.Is(err, store.ErrCorrupt) {
					t.Fatalf("staging advanced beyond corrupt identity: %v", err)
				}
				return
			}
			checkBackend(t, b.stageChanges(row, raw, tombstone))
			row, raw, err = b.readConnection(row.Project)
			checkBackend(t, err)
			switch scenario {
			case "missing snapshot":
				write := tracking.TodoistReplicaChange{Changes: []store.Change{{Namespace: ns, Key: "task." + key, Delete: true}}}
				checkBackend(t, b.commit(row, "fixture-missing-snapshot", write))
			case "invalid snapshot":
				saveFault(t, b, ns, "task."+key, []byte(`{"unsupported":true}`))
			case "invalid issue":
				saveFault(t, b, row.issueNamespace(), quarantineID(row, changeRow{"task", child}), []byte(`{"unsupported":true}`))
			}
			if err := b.applyPending(row, raw); !errors.Is(err, store.ErrCorrupt) {
				t.Fatalf("lifecycle advanced beyond corrupt deferred state: %v", err)
			}
			after, _, err := b.readConnection(row.Project)
			checkBackend(t, err)
			if after.Pending != row.Pending || after.Token != tombstone.Token {
				t.Fatalf("durable pending lifecycle was lost: %+v", after)
			}
		})
	}
}

func TestTodoistIssuePageKeepsLargeContentObservationsReachable(t *testing.T) {
	b, row, _ := backendFixture(t)
	write := tracking.TodoistReplicaChange{}
	description := strings.Repeat("x", maxResponse/2)
	for _, key := range []string{"first", "second"} {
		wire := fixtureRemote(ResourceID(key), row.RemoteProject, "", false)
		wire = changeFixtureTask(t, wire, "description", description)
		write.Put(row.issueNamespace(), key, syncIssue{
			Issue:       Issue{ID: key, Reason: conflictContent, Version: 1, Generation: row.Generation},
			Observation: wire,
		})
	}
	checkBackend(t, b.commit(row, "fixture-large-issues", write))
	first, next, err := b.Issues(row.Project, "")
	checkBackend(t, err)
	if len(first) != 1 || first[0].ID != "first" || first[0].Content.Description != description || next != "first" {
		t.Fatalf("first issue page lost evidence or cursor: count=%d next=%q", len(first), next)
	}
	second, next, err := b.Issues(row.Project, next)
	checkBackend(t, err)
	if len(second) != 1 || second[0].ID != "second" || second[0].Content.Description != description || next != "" {
		t.Fatalf("second issue page lost evidence or cursor: count=%d next=%q", len(second), next)
	}
}
