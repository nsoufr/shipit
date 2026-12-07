// Package publication journals caller-authorized SCM writes using a store
// already held by the daemon. It neither opens the database nor authorizes runs.
package publication

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"

	"github.com/contribyard/shipit/internal/scm"
	"github.com/contribyard/shipit/internal/store"
)

const namespace = "scm-publication"

var (
	ErrUncertain      = errors.New("SCM publication outcome is uncertain")
	ErrIntentConflict = errors.New("SCM publication operation already has a different intent or provider scope")
	ErrUnknown        = errors.New("SCM publication operation does not exist")
)

type Status string

const (
	Prepared  Status = "prepared"
	Uncertain Status = "uncertain"
	Confirmed Status = "confirmed"
	Observed  Status = "observed"
)

type Result struct {
	ID      string
	Status  Status
	Receipt scm.PublicationReceipt
}

type entry struct {
	Intent scm.Publication
	Scope  scm.PublicationScope
	Marker string
	Result Result
}

type journal interface {
	Get(namespace, key string) ([]byte, error)
	WriteIf([]store.Condition, []store.Change, []store.NewEvent) error
}

type Service struct {
	db       journal
	provider scm.PublicationProvider
	scope    scm.PublicationScope
}

// DispatchCommit can include caller authority in the journal's one-shot CAS.
// A successful commit must write all supplied conditions, changes and events
// together with any caller records.
type DispatchCommit func([]store.Condition, []store.Change, []store.NewEvent) error

// New binds a trusted provider to the daemon's existing database handle.
func New(db *store.Store, provider scm.PublicationProvider) *Service {
	return &Service{db: db, provider: provider, scope: provider.Scope()}
}

// Publish records an immutable operation ID and intent before contacting the
// provider. Only a prepared operation may claim permission for one POST.
func (s *Service) Publish(ctx context.Context, intent scm.Publication) (Result, error) {
	return s.PublishWithDispatch(ctx, intent, s.db.WriteIf)
}

// PublishWithDispatch commits the dispatch fence after read-only preparation.
// The supplied writer participates only in that fence.
func (s *Service) PublishWithDispatch(ctx context.Context, intent scm.Publication, commit DispatchCommit) (Result, error) {
	row, raw, err := s.load(ctx, intent)
	if err != nil {
		return Result{}, err
	}
	if raw == nil {
		row = entry{
			Intent: intent, Scope: s.scope, Marker: rand.Text(),
			Result: Result{ID: intent.ID, Status: Prepared},
		}
		raw, err = s.save(row, nil)
		if errors.Is(err, store.ErrConflict) {
			// An immutable row won the initial CAS; reload and compare it.
			row, raw, err = s.load(ctx, intent)
		}
		if err != nil {
			return Result{ID: intent.ID}, err
		}
	}
	if row.Result.Status != Prepared {
		return outcome(row.Result)
	}
	send, err := s.provider.PreparePublication(ctx, intent, row.Marker)
	if err != nil {
		return row.Result, err
	}
	if err := ctx.Err(); err != nil {
		return row.Result, err
	}
	row.Result.Status = Uncertain
	fenced, err := saveWith(commit, row, raw)
	if err != nil {
		// A failed or uncertain fence commit never authorizes transmission.
		return row.Result, errors.Join(ErrUncertain, err)
	}
	receipt, err := send(ctx)
	return s.finish(row, fenced, receipt, err, scm.CreatedPublication)
}

// Reconcile reads only. Listing absence never clears the dispatch fence.
func (s *Service) Reconcile(ctx context.Context, intent scm.Publication) (Result, error) {
	row, raw, err := s.load(ctx, intent)
	if err != nil {
		return Result{}, err
	}
	if raw == nil {
		return Result{ID: intent.ID}, ErrUnknown
	}
	known := row.Result.Receipt
	if row.Result.Status != Uncertain ||
		(known.ObjectID != 0 && (intent.Kind == scm.PublishDraft || known.Head != intent.Head)) {
		// Keep known after-dispatch evidence. Later mutable PR metadata cannot
		// prove a previously mismatched draft had the intended create subject.
		return outcome(row.Result)
	}
	receipt, err := s.provider.FindPublication(ctx, intent, row.Marker)
	if known.ObjectID != 0 && (err != nil || receipt.ObjectID != known.ObjectID) {
		return row.Result, errors.Join(ErrUncertain, err)
	}
	return s.finish(row, raw, receipt, err, scm.ListedPublication)
}

func (s *Service) finish(row entry, prior []byte, receipt scm.PublicationReceipt, remoteErr error, source scm.PublicationEvidence) (Result, error) {
	if receipt.ObjectID == 0 {
		return row.Result, errors.Join(ErrUncertain, remoteErr)
	}
	receipt.Evidence = source
	row.Result.Receipt = receipt
	if remoteErr == nil {
		row.Result.Status = Confirmed
		if row.Intent.Kind == scm.PublishDraft && source == scm.ListedPublication {
			row.Result.Status = Observed
		}
	}
	_, err := s.save(row, prior)
	if errors.Is(err, store.ErrConflict) && row.Intent.Kind == scm.PublishDraft && source == scm.CreatedPublication {
		// A listing can win the receipt transaction while the POST reply is
		// in flight. Its evidence cannot establish the creation-time revisions.
		current, raw, loadErr := s.load(context.Background(), row.Intent)
		if loadErr != nil {
			err = loadErr
		} else if current.Marker == row.Marker && current.Result.Receipt.Evidence == scm.ListedPublication {
			_, err = s.save(row, raw)
		}
	}
	if err != nil {
		// Return discovered provider evidence but never claim a durable receipt.
		row.Result.Status = Uncertain
		return row.Result, errors.Join(ErrUncertain, remoteErr, err)
	}
	if remoteErr != nil {
		return row.Result, errors.Join(ErrUncertain, remoteErr)
	}
	return outcome(row.Result)
}

func outcome(result Result) (Result, error) {
	if result.Status == Uncertain || result.Status == Observed {
		return result, ErrUncertain
	}
	return result, nil
}

func (s *Service) load(ctx context.Context, intent scm.Publication) (entry, []byte, error) {
	if !intent.Valid() {
		return entry{}, nil, &scm.Error{Kind: scm.InvalidInput, Operation: "publication intent"}
	}
	if err := ctx.Err(); err != nil {
		return entry{}, nil, err
	}
	raw, err := s.db.Get(namespace, intent.ID)
	if err != nil || raw == nil {
		return entry{}, nil, err
	}
	var row entry
	if json.Unmarshal(raw, &row) != nil || row.Result.ID != intent.ID || row.Marker == "" {
		return entry{}, nil, store.ErrCorrupt
	}
	if row.Intent != intent || row.Scope != s.scope {
		return entry{}, nil, ErrIntentConflict
	}
	switch row.Result.Status {
	case Prepared, Uncertain, Confirmed, Observed:
		return row, raw, nil
	default:
		return entry{}, nil, store.ErrCorrupt
	}
}

func (s *Service) save(row entry, prior []byte) ([]byte, error) {
	return saveWith(s.db.WriteIf, row, prior)
}

func saveWith(commit DispatchCommit, row entry, prior []byte) ([]byte, error) {
	// The record and event consist solely of JSON-compatible scalar values.
	data, _ := json.Marshal(row)
	event, _ := json.Marshal(row.Result)
	err := commit([]store.Condition{{Namespace: namespace, Key: row.Intent.ID, Expected: prior}},
		[]store.Change{{Namespace: namespace, Key: row.Intent.ID, Value: data}},
		[]store.NewEvent{{Namespace: namespace, Data: event}})
	return data, err
}
