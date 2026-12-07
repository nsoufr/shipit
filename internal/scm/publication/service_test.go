package publication

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/contribyard/shipit/internal/project"
	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

type fakeProvider struct {
	scope   scm.PublicationScope
	prepare func(context.Context, scm.Publication, string) (func(context.Context) (scm.PublicationReceipt, error), error)
	find    func(context.Context, scm.Publication, string) (scm.PublicationReceipt, error)
}

func (f *fakeProvider) Scope() scm.PublicationScope { return f.scope }

func (f *fakeProvider) PreparePublication(ctx context.Context, i scm.Publication, m string) (func(context.Context) (scm.PublicationReceipt, error), error) {
	return f.prepare(ctx, i, m)
}

func (f *fakeProvider) FindPublication(ctx context.Context, i scm.Publication, m string) (scm.PublicationReceipt, error) {
	return f.find(ctx, i, m)
}

func fixture(t *testing.T) (*store.Store, string, scm.Publication, *fakeProvider, scm.PublicationReceipt) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "db")
	db := reopen(t, path)
	repo := scm.Repository{Owner: "org", Name: "repo", ID: 11}
	intent := scm.Publication{
		ID: "task-run-1", Project: project.ID(strings.Repeat("a", 64)), Kind: scm.PublishReport,
		Pull: scm.PullRequest{Repository: repo, Number: 5}, PullID: 51,
		Head: scm.PublicationRevision{Repository: repo, Branch: "topic", SHA: strings.Repeat("b", 40)}, Body: "evidence",
	}
	provider := &fakeProvider{scope: scm.PublicationScope{Provider: "synthetic", Endpoint: "https://first.example", AuthorID: 7}}
	receipt := scm.PublicationReceipt{Pull: intent.Pull, PullID: intent.PullID, ObjectID: 91, AuthorID: 7, Head: intent.Head}
	return db, path, intent, provider, receipt
}

func reopen(t *testing.T, path string) *store.Store {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db
}

func TestPublicationStorageFailureAfterProviderCommit(t *testing.T) {
	db, path, intent, provider, receipt := fixture(t)
	var searchMarker string
	provider.prepare = func(_ context.Context, got scm.Publication, marker string) (func(context.Context) (scm.PublicationReceipt, error), error) {
		if got != intent || len(marker) < 26 {
			t.Fatalf("wrong persisted correlation: %+v, %q", got, marker)
		}
		searchMarker = marker
		return func(context.Context) (scm.PublicationReceipt, error) {
			// The provider committed and returned a response. Persistence fails
			// while storing the receipt, after the dispatch fence is durable.
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			return receipt, nil
		}, nil
	}
	service := New(db, provider)
	first, err := service.Publish(t.Context(), intent)
	if !errors.Is(err, ErrUncertain) || !errors.Is(err, store.ErrClosed) || first.Status != Uncertain ||
		first.Receipt.ObjectID != receipt.ObjectID || first.Receipt.Evidence != scm.CreatedPublication {
		t.Fatalf("storage failure obscured remote response: %+v, %v", first, err)
	}
	db = reopen(t, path)
	service = New(db, provider)
	provider.prepare = nil
	replayed, err := service.Publish(t.Context(), intent)
	if !errors.Is(err, ErrUncertain) || replayed.Status != Uncertain || replayed.Receipt.ObjectID != 0 {
		t.Fatalf("reopen lost uncertain dispatch: %+v, %v", replayed, err)
	}
	provider.find = func(_ context.Context, got scm.Publication, marker string) (scm.PublicationReceipt, error) {
		if got != intent || marker != searchMarker {
			t.Fatalf("reopen changed intent or marker: %+v, %q", got, marker)
		}
		return receipt, nil
	}
	final, err := service.Reconcile(t.Context(), intent)
	if err != nil || final.Status != Confirmed || final.Receipt.Evidence != scm.ListedPublication || final.Receipt.ObjectID != receipt.ObjectID {
		t.Fatalf("receipt could not be reconciled: %+v, %v", final, err)
	}
	events, err := db.Events(0, 10)
	if err != nil || len(events) != 3 {
		t.Fatalf("expected preparation, fence and confirmation audit: %+v, %v", events, err)
	}
	for i, want := range []Status{Prepared, Uncertain, Confirmed} {
		var event Result
		if events[i].Namespace != namespace || json.Unmarshal(events[i].Data, &event) != nil || event.ID != intent.ID ||
			event.Status != want || strings.Contains(string(events[i].Data), searchMarker) ||
			strings.Contains(string(events[i].Data), intent.Body) {
			t.Fatalf("bad audit event %d: %s", i, events[i].Data)
		}
	}
}

func TestConcurrentPublicationOneDispatch(t *testing.T) {
	db, _, intent, provider, receipt := fixture(t)
	preparing := make(chan string, 2)
	unblock := make(chan struct{})
	var sends atomic.Int32
	provider.prepare = func(_ context.Context, _ scm.Publication, marker string) (func(context.Context) (scm.PublicationReceipt, error), error) {
		preparing <- marker
		<-unblock
		return func(context.Context) (scm.PublicationReceipt, error) {
			sends.Add(1)
			return receipt, nil
		}, nil
	}
	var joined sync.WaitGroup
	results := make(chan Result, 2)
	errs := make(chan error, 2)
	for range 2 {
		joined.Go(func() {
			got, err := New(db, provider).Publish(t.Context(), intent)
			results <- got
			errs <- err
		})
	}
	firstMark, secondMark := <-preparing, <-preparing
	close(unblock)
	joined.Wait()
	close(results)
	close(errs)
	if firstMark != secondMark || sends.Load() != 1 {
		t.Fatalf("inconsistent immutable row or duplicate send: %q %q, %d", firstMark, secondMark, sends.Load())
	}
	statuses := map[Status]int{}
	for item := range results {
		statuses[item.Status]++
	}
	var success, fenced int
	for err := range errs {
		if err == nil {
			success++
		}
		if errors.Is(err, ErrUncertain) && errors.Is(err, store.ErrConflict) {
			fenced++
		}
	}
	if success != 1 || fenced != 1 || statuses[Confirmed] != 1 || statuses[Uncertain] != 1 {
		t.Fatalf("unexpected concurrent results: %v, successes=%d fences=%d", statuses, success, fenced)
	}
}

func TestPublicationRetryBeforeFenceAndImmutableScope(t *testing.T) {
	db, _, intent, provider, receipt := fixture(t)
	failure := &scm.Error{Kind: scm.RateLimited, Operation: "fixture"}
	provider.prepare = func(context.Context, scm.Publication, string) (func(context.Context) (scm.PublicationReceipt, error), error) {
		return nil, failure
	}
	service := New(db, provider)
	if result, err := service.Reconcile(t.Context(), intent); !errors.Is(err, ErrUnknown) || result.ID != intent.ID {
		t.Fatalf("reconciliation created a new operation: %+v, %v", result, err)
	}
	if result, err := service.Publish(t.Context(), intent); !errors.Is(err, failure) || result.Status != Prepared {
		t.Fatalf("preflight error must stay retryable: %+v, %v", result, err)
	}
	if result, err := service.Reconcile(t.Context(), intent); err != nil || result.Status != Prepared {
		t.Fatalf("reconciliation crossed unclaimed fence: %+v, %v", result, err)
	}
	changed := intent
	changed.Body += " changed"
	if _, err := service.Publish(t.Context(), changed); !errors.Is(err, ErrIntentConflict) {
		t.Fatalf("changed payload %v", err)
	}
	changed = intent
	changed.Project = project.ID(strings.Repeat("b", 64))
	if _, err := service.Reconcile(t.Context(), changed); !errors.Is(err, ErrIntentConflict) {
		t.Fatalf("changed project %v", err)
	}
	other := *provider
	other.scope.Endpoint = "https://second.example"
	if _, err := New(db, &other).Publish(t.Context(), intent); !errors.Is(err, ErrIntentConflict) {
		t.Fatalf("changed endpoint %v", err)
	}
	other = *provider
	other.scope.AuthorID++
	if _, err := New(db, &other).Publish(t.Context(), intent); !errors.Is(err, ErrIntentConflict) {
		t.Fatalf("changed author %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	provider.prepare = func(context.Context, scm.Publication, string) (func(context.Context) (scm.PublicationReceipt, error), error) {
		cancel()
		return nil, nil
	}
	if result, err := service.Publish(ctx, intent); !errors.Is(err, context.Canceled) || result.Status != Prepared {
		t.Fatalf("cancellation before dispatch: %+v, %v", result, err)
	}
	if _, err := service.Publish(ctx, intent); !errors.Is(err, context.Canceled) {
		t.Fatalf("initial cancellation: %v", err)
	}
	provider.prepare = func(context.Context, scm.Publication, string) (func(context.Context) (scm.PublicationReceipt, error), error) {
		return func(context.Context) (scm.PublicationReceipt, error) { return receipt, nil }, nil
	}
	if result, err := service.Publish(t.Context(), intent); err != nil || result.Status != Confirmed {
		t.Fatalf("failed valid retry: %+v, %v", result, err)
	}
}

type rejectingJournal struct {
	journal
	reject func([]store.Condition) bool
}

func (j rejectingJournal) WriteIf(c []store.Condition, changes []store.Change, events []store.NewEvent) error {
	if j.reject(c) {
		return store.ErrStorage
	}
	return j.journal.WriteIf(c, changes, events)
}

func TestPublicationRefusesUncommittedFencesAndCorruptRows(t *testing.T) {
	db, _, intent, provider, _ := fixture(t)
	service := New(db, provider)
	invalid := intent
	invalid.ID = "../../bad"
	if _, err := service.Publish(t.Context(), invalid); err == nil {
		t.Fatal("accepted invalid operation ID")
	}
	service.db = rejectingJournal{db, func(c []store.Condition) bool { return c[0].Expected == nil }}
	if result, err := service.Publish(t.Context(), intent); !errors.Is(err, store.ErrStorage) || result.ID != intent.ID {
		t.Fatalf("initial write failure allowed provider preparation: %+v, %v", result, err)
	}
	service.db = rejectingJournal{db, func(c []store.Condition) bool { return c[0].Expected != nil }}
	provider.prepare = func(context.Context, scm.Publication, string) (func(context.Context) (scm.PublicationReceipt, error), error) {
		return nil, nil
	}
	if result, err := service.Publish(t.Context(), intent); !errors.Is(err, ErrUncertain) || !errors.Is(err, store.ErrStorage) || result.Status != Uncertain {
		t.Fatalf("failed fence allowed dispatch: %+v, %v", result, err)
	}
	service.db = db
	row, _, err := service.load(t.Context(), intent)
	if err != nil || row.Result.Status != Prepared {
		t.Fatalf("bad preserved intent: %+v, %v", row, err)
	}
	row.Result.Status = "fabricated"
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	for _, bytes := range [][]byte{raw, []byte("{bad"), []byte("{}")} {
		if err := db.Write([]store.Change{{Namespace: namespace, Key: intent.ID, Value: bytes}}, []store.NewEvent{{Namespace: namespace, Data: []byte("fixture")}}); err != nil {
			t.Fatal(err)
		}
		if _, err := service.Publish(t.Context(), intent); !errors.Is(err, store.ErrCorrupt) {
			t.Fatalf("bad row accepted: %q, %v", bytes, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Reconcile(t.Context(), intent); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("store read failure: %v", err)
	}
}

func TestJournalDistinguishesDraftObservationAndKnownDrift(t *testing.T) {
	for _, tc := range []struct {
		name  string
		drift bool
	}{
		{"lost response allows current observation", false},
		{"known drift cannot be reinterpreted", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, _, intent, provider, receipt := fixture(t)
			intent.Kind, intent.Pull.Number, intent.PullID, intent.Title = scm.PublishDraft, 0, 0, "Draft"
			intent.Base = scm.PublicationRevision{Repository: intent.Pull.Repository, Branch: "main", SHA: strings.Repeat("c", 40)}
			receipt.Base = intent.Base
			provider.prepare = func(context.Context, scm.Publication, string) (func(context.Context) (scm.PublicationReceipt, error), error) {
				return func(context.Context) (scm.PublicationReceipt, error) {
					if tc.drift {
						receipt.Head.SHA = strings.Repeat("d", 40)
						return receipt, &scm.Error{Kind: scm.Incoherent, Operation: "observed branch drift"}
					}
					return scm.PublicationReceipt{}, &scm.Error{Kind: scm.Transport, Operation: "lost response"}
				}, nil
			}
			provider.find = func(context.Context, scm.Publication, string) (scm.PublicationReceipt, error) {
				if tc.drift {
					t.Fatal("provider should not reinterpret a known drift")
				}
				receipt.Head = intent.Head
				return receipt, nil
			}
			s := New(db, provider)
			first, err := s.Publish(t.Context(), intent)
			if !errors.Is(err, ErrUncertain) || first.Status != Uncertain {
				t.Fatalf("unexpected dispatch result: %+v %v", first, err)
			}
			reconciled, err := s.Reconcile(t.Context(), intent)
			if !errors.Is(err, ErrUncertain) {
				t.Fatalf("reconciliation implied exact creation %+v %v", reconciled, err)
			}
			if tc.drift {
				if reconciled != first || reconciled.Receipt.Head == intent.Head || reconciled.Receipt.Evidence != scm.CreatedPublication {
					t.Fatalf("known drift lost: %+v %+v", first, reconciled)
				}
			} else if reconciled.Status != Observed || reconciled.Receipt.Head != intent.Head || reconciled.Receipt.Evidence != scm.ListedPublication {
				t.Fatalf("expected current draft observation: %+v", reconciled)
			}
		})
	}
}

func TestPublicationCanRecoverParentVerificationWithoutSwitchingObject(t *testing.T) {
	db, _, intent, provider, receipt := fixture(t)
	provider.prepare = func(context.Context, scm.Publication, string) (func(context.Context) (scm.PublicationReceipt, error), error) {
		return func(context.Context) (scm.PublicationReceipt, error) {
			return receipt, &scm.Error{Kind: scm.Unavailable, Operation: "confirm parent"}
		}, nil
	}
	s := New(db, provider)
	first, err := s.Publish(t.Context(), intent)
	if !errors.Is(err, ErrUncertain) || first.Receipt.ObjectID != receipt.ObjectID || first.Receipt.Head != intent.Head {
		t.Fatalf("initial partial receipt %+v %v", first, err)
	}
	provider.find = func(context.Context, scm.Publication, string) (scm.PublicationReceipt, error) {
		other := receipt
		other.ObjectID++
		return other, nil
	}
	again, err := s.Reconcile(t.Context(), intent)
	if !errors.Is(err, ErrUncertain) || again != first {
		t.Fatalf("reconciliation retargeted receipt %+v %v", again, err)
	}
	provider.find = func(context.Context, scm.Publication, string) (scm.PublicationReceipt, error) { return receipt, nil }
	final, err := s.Reconcile(t.Context(), intent)
	if err != nil || final.Status != Confirmed || final.Receipt.ObjectID != receipt.ObjectID || final.Receipt.Evidence != scm.ListedPublication {
		t.Fatalf("reconciliation lost stable object %+v %v", final, err)
	}
}

type receiptRaceJournal struct {
	journal
	failRead bool
	failSave error
	marker   scm.PublicationEvidence
}

func (j *receiptRaceJournal) Get(namespace, key string) ([]byte, error) {
	if j.failRead {
		return nil, store.ErrStorage
	}
	return j.journal.Get(namespace, key)
}

func (j *receiptRaceJournal) WriteIf(c []store.Condition, changes []store.Change, events []store.NewEvent) error {
	var previous entry
	if json.Unmarshal(c[0].Expected, &previous) == nil && previous.Result.Status == Uncertain &&
		previous.Result.Receipt.Evidence == j.marker && j.failSave != nil {
		return j.failSave
	}
	return j.journal.WriteIf(c, changes, events)
}

func TestDraftReceiptSupersedesListingInJournal(t *testing.T) {
	for _, name := range []string{"exact", "drift", "partial listing", "reload fails", "retry write fails", "no listing winner"} {
		t.Run(name, func(t *testing.T) {
			db, _, intent, provider, listed := fixture(t)
			intent.Kind, intent.Pull.Number, intent.PullID, intent.Title = scm.PublishDraft, 0, 0, "Draft"
			intent.Base = intent.Head
			intent.Base.Branch = "main"
			listed.Base = intent.Base
			created := listed
			var createErr, listErr, wantError error
			if name == "drift" {
				created.Head.SHA = strings.Repeat("c", 40)
				createErr = &scm.Error{Kind: scm.Incoherent, Operation: "draft receipt"}
			}
			if name == "partial listing" || name == "retry write fails" {
				listed.Head.SHA = strings.Repeat("d", 40)
				listErr = &scm.Error{Kind: scm.Incoherent, Operation: "draft listing"}
			}
			writer := New(db, provider)
			j := &receiptRaceJournal{journal: db}
			writer.db = j
			provider.find = func(context.Context, scm.Publication, string) (scm.PublicationReceipt, error) {
				return listed, listErr
			}
			var observation Result
			var posts int
			provider.prepare = func(context.Context, scm.Publication, string) (func(context.Context) (scm.PublicationReceipt, error), error) {
				return func(context.Context) (scm.PublicationReceipt, error) {
					posts++
					if name != "no listing winner" {
						var err error
						observation, err = New(db, provider).Reconcile(t.Context(), intent)
						if !errors.Is(err, ErrUncertain) || observation.Receipt.Evidence != scm.ListedPublication {
							t.Fatalf("concurrent listing missing: %+v %v", observation, err)
						}
					}
					switch name {
					case "reload fails":
						j.failRead, wantError = true, store.ErrStorage
					case "retry write fails":
						j.marker, j.failSave, wantError = scm.ListedPublication, store.ErrStorage, store.ErrStorage
					case "no listing winner":
						j.failSave, wantError = store.ErrConflict, store.ErrConflict
					}
					return created, createErr
				}, nil
			}
			got, err := writer.Publish(t.Context(), intent)
			created.Evidence = scm.CreatedPublication
			if got.Receipt != created || posts != 1 {
				t.Fatalf("create receipt %+v, posts %d, error %v", got, posts, err)
			}
			want := Confirmed
			if createErr != nil || wantError != nil {
				want = Uncertain
				if !errors.Is(err, ErrUncertain) || (wantError != nil && !errors.Is(err, wantError)) {
					t.Fatalf("expected uncertain result with cause %v, got %v", wantError, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if got.Status != want {
				t.Fatalf("status %s, want %s", got.Status, want)
			}
			replay, _ := New(db, provider).Publish(t.Context(), intent)
			switch {
			case name == "no listing winner":
				if replay.Status != Uncertain || replay.Receipt.ObjectID != 0 {
					t.Fatalf("unexpected durable receipt: %+v", replay)
				}
			case wantError != nil:
				if replay != observation {
					t.Fatalf("failed update changed the durable listing: %+v", replay)
				}
			default:
				again, _ := New(db, provider).Reconcile(t.Context(), intent)
				if replay != got || again != got {
					t.Fatalf("create receipt lost: replay %+v, reconcile %+v", replay, again)
				}
				events, err := db.Events(0, 10)
				var last Result
				if err != nil || len(events) != 4 || json.Unmarshal(events[3].Data, &last) != nil || last != got {
					t.Fatalf("missing atomic creation event: %+v %v", events, err)
				}
			}
			if posts != 1 {
				t.Fatalf("replay sent another POST: %d", posts)
			}
		})
	}
}
