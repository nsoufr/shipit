// Package store manages Shipit's local bbolt records and event history.
package store

import (
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"sync"
	"syscall"

	bolt "go.etcd.io/bbolt"
	bolterr "go.etcd.io/bbolt/errors"
	"golang.org/x/sys/unix"
)

var (
	ErrInvalid    = errors.New("invalid store input")
	ErrConflict   = errors.New("store condition did not match")
	ErrCorrupt    = errors.New("corrupt Shipit database")
	ErrVersion    = errors.New("unsupported Shipit database schema")
	ErrLocked     = errors.New("database is in use")
	ErrClosed     = errors.New("database is closed")
	ErrUnsafeFile = errors.New("store requires a private regular file and an owned directory")
	ErrStorage    = errors.New("database storage operation failed")
	// ErrPublished means publication succeeded but directory sync failed.
	ErrPublished = errors.New("database published but directory sync failed")
)

const (
	metaBucket     = "meta"
	recordBucket   = "records"
	eventBucket    = "events"
	versionKey     = "version"
	currentVersion = 2
)

// Store holds exclusive ownership of an open database. Its methods can be
// called concurrently. Close releases ownership after in-flight transactions finish.
type Store struct {
	db        *bolt.DB
	writer    chan struct{}
	owner     *os.File
	closeOnce sync.Once
	closeErr  error
	// committed is closed by the next successful write transaction.
	committedMu sync.Mutex
	committed   chan struct{}
}

// Change replaces a record's value or deletes the record if Delete is set.
type Change struct {
	Namespace string
	Key       string
	Value     []byte
	Delete    bool
}

// Condition requires a record to have exactly Expected bytes. A nil
// Expected requires the record to be absent, distinct from an empty value.
type Condition struct {
	Namespace string
	Key       string
	Expected  []byte
}

// NewEvent is an opaque event payload in a named namespace.
type NewEvent struct {
	Namespace string
	Data      []byte
}

// Event is an entry in the database-wide log. IDs are positive and ordered.
type Event struct {
	ID        uint64
	Namespace string
	Data      []byte
}

// Open opens or initializes the database in an existing directory. An existing
// file must have a supported schema. A second owner gets ErrLocked.
func Open(path string) (*Store, error) {
	p, err := locate(path)
	if err != nil {
		return nil, err
	}
	defer p.close()
	owner, err := p.lockOwner()
	if err != nil {
		return nil, err
	}

	version, err := p.inspect()
	if errors.Is(err, fs.ErrNotExist) {
		err = p.initialize()
		version = currentVersion
	}
	if err != nil {
		return nil, errors.Join(err, safeError(owner.Close()))
	}
	db, err := p.writable(version)
	if err != nil {
		return nil, errors.Join(err, safeError(owner.Close()))
	}
	return &Store{db: db, owner: owner, writer: make(chan struct{}, 1)}, nil
}

// Close is idempotent.
func (s *Store) Close() error {
	s.closeOnce.Do(func() {
		dbErr := safeError(s.db.Close())
		// A fork can briefly retain a copy of the owner descriptor before exec.
		unlockErr := unix.Flock(int(s.owner.Fd()), unix.LOCK_UN)
		s.closeErr = errors.Join(dbErr, unlockErr, safeError(s.owner.Close()))
	})
	return s.closeErr
}

// Get returns a private copy of a record value, or nil if the record is absent.
func (s *Store) Get(namespace, key string) ([]byte, error) {
	if !validKey(namespace) || !validKey(key) {
		return nil, ErrInvalid
	}
	var result []byte
	err := s.ReadRecords(func(view RecordView) error {
		result = view.get(namespace, key)
		return nil
	})
	return result, err
}

func recordValue(records *bolt.Bucket, namespace, key string) []byte {
	if bucket := records.Bucket([]byte(namespace)); bucket != nil {
		return bucket.Get([]byte(key))
	}
	return nil
}

// Write commits the changes and events in one transaction. A batch with
// record changes must include at least one event describing those changes.
// Events are assigned IDs in input order.
func (s *Store) Write(changes []Change, events []NewEvent) error {
	return s.WriteIf(nil, changes, events)
}

// WriteIf checks all conditions against the current records inside the write
// transaction. A mismatch returns ErrConflict with no changes or new events.
// A successful batch follows the same rules as Write.
func (s *Store) WriteIf(conditions []Condition, changes []Change, events []NewEvent) error {
	if len(changes) != 0 && len(events) == 0 {
		return ErrInvalid
	}
	return transactionError(s.write(context.Background(), func(tx *bolt.Tx) error {
		records := tx.Bucket([]byte(recordBucket))
		if err := (RecordView{records: records}).CheckConditions(conditions); err != nil {
			return err
		}
		return applyBatch(tx, records, changes, events)
	}))
}

// write admits at most one Store writer to bbolt. Transactions already
// admitted to bbolt retain its normal commit and durability guarantees.
func (s *Store) write(ctx context.Context, update func(*bolt.Tx) error) error {
	select {
	case s.writer <- struct{}{}:
		defer func() { <-s.writer }()
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := s.db.Update(update)
	if err == nil {
		s.announce()
	}
	return err
}

// Committed returns a channel that the next successful write transaction
// closes. Take it before reading so that no commit is missed.
func (s *Store) Committed() <-chan struct{} {
	s.committedMu.Lock()
	defer s.committedMu.Unlock()
	if s.committed == nil {
		s.committed = make(chan struct{})
	}
	return s.committed
}

func (s *Store) announce() {
	s.committedMu.Lock()
	defer s.committedMu.Unlock()
	if s.committed != nil {
		close(s.committed)
		s.committed = nil
	}
}

func applyBatch(tx *bolt.Tx, records *bolt.Bucket, changes []Change, events []NewEvent) error {
	for _, entry := range events {
		if err := appendEvent(tx.Bucket([]byte(eventBucket)), entry); err != nil {
			return err
		}
	}
	for _, change := range changes {
		if err := applyChange(records, change); err != nil {
			return err
		}
	}
	return nil
}

func transactionError(err error) error {
	var code syscall.Errno
	switch {
	case err == nil || errors.Is(err, ErrInvalid) || errors.Is(err, ErrConflict):
		return err
	case errors.Is(err, bolterr.ErrDatabaseNotOpen):
		return ErrClosed
	case errors.As(err, &code):
		return code
	default:
		// Some bbolt I/O errors format filenames without preserving the
		// underlying error. Keep the cause only when it is safe to expose.
		return ErrStorage
	}
}

func applyChange(records *bolt.Bucket, change Change) error {
	if !validKey(change.Namespace) || !validKey(change.Key) || len(change.Value) > bolt.MaxValueSize {
		return ErrInvalid
	}
	namespace, key := []byte(change.Namespace), []byte(change.Key)
	if change.Delete {
		if bucket := records.Bucket(namespace); bucket != nil {
			return bucket.Delete(key)
		}
		return nil
	}
	bucket, err := records.CreateBucketIfNotExists(namespace)
	if err != nil {
		return err
	}
	return bucket.Put(key, change.Value)
}

func appendEvent(log *bolt.Bucket, event NewEvent) error {
	if !validKey(event.Namespace) || len(event.Data) > bolt.MaxValueSize-2-len(event.Namespace) {
		return ErrInvalid
	}
	if log.Sequence() == ^uint64(0) {
		return ErrInvalid
	}
	id, err := log.NextSequence()
	if err != nil {
		return err
	}
	// A two-byte namespace length precedes the namespace and opaque payload.
	size := len(event.Namespace)
	data := make([]byte, 0, 2+size+len(event.Data))
	data = append(data, byte((size>>8)&255), byte(size&255))
	data = append(data, event.Namespace...)
	data = append(data, event.Data...)
	return log.Put(encodeNumber(id), data)
}

// Events returns up to limit independent copies of the events after the
// exclusive ID, ordered from oldest to newest. Use zero to read from the start.
func (s *Store) Events(after uint64, limit int) ([]Event, error) {
	if limit <= 0 {
		return nil, ErrInvalid
	}
	var result []Event
	err := s.ReadRecords(func(view RecordView) error {
		result = view.Events(after, limit)
		return nil
	})
	return result, err
}

func validKey(name string) bool {
	return len(name) > 0 && len(name) <= bolt.MaxKeySize
}

func encodeNumber(value uint64) []byte {
	return binary.BigEndian.AppendUint64(nil, value)
}

// Filesystem wrappers can contain user paths. Return the underlying error only.
func safeError(err error) error {
	var pathErr *os.PathError
	switch {
	case errors.As(err, &pathErr):
		return pathErr.Err
	case errors.Is(err, bolterr.ErrDatabaseNotOpen):
		return ErrClosed
	default:
		return err
	}
}
