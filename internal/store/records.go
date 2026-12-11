package store

import (
	"bytes"
	"context"
	"encoding/binary"

	bolt "go.etcd.io/bbolt"
)

// Record is a named value from a Scan.
type Record struct {
	Key   string
	Value []byte
}

// RecordView reads one coherent snapshot of the store's records. Use it only
// within its ReadRecords callback. Record values returned by the view are copies.
type RecordView struct {
	records *bolt.Bucket
	events  *bolt.Bucket
}

// ReadRecords runs read in a read-only transaction and returns its error.
// The callback must finish before starting a store mutation.
func (s *Store) ReadRecords(read func(RecordView) error) error {
	return safeError(s.db.View(func(tx *bolt.Tx) error {
		return read(RecordView{records: tx.Bucket([]byte(recordBucket)), events: tx.Bucket([]byte(eventBucket))})
	}))
}

// Get returns a copy of the record value, or nil if the record is absent.
func (v RecordView) Get(namespace, key string) ([]byte, error) {
	if !validKey(namespace) || !validKey(key) {
		return nil, ErrInvalid
	}
	return v.get(namespace, key), nil
}

func (v RecordView) get(namespace, key string) []byte {
	return bytes.Clone(recordValue(v.records, namespace, key))
}

// CheckConditions verifies exact record values inside this snapshot.
func (v RecordView) CheckConditions(conditions []Condition) error {
	for _, condition := range conditions {
		if !validKey(condition.Namespace) || !validKey(condition.Key) {
			return ErrInvalid
		}
		value := recordValue(v.records, condition.Namespace, condition.Key)
		if (value == nil) != (condition.Expected == nil) || !bytes.Equal(value, condition.Expected) {
			return ErrConflict
		}
	}
	return nil
}

// Scan returns up to limit records in ascending bytewise key order, starting
// strictly after after. An empty after starts at the first key. Results own
// their values independently of the database.
func (s *Store) Scan(namespace, after string, limit int) ([]Record, error) {
	if !validScan(namespace, after, limit) {
		return nil, ErrInvalid
	}
	var rows []Record
	err := s.ReadRecords(func(view RecordView) error {
		rows = view.scan(namespace, after, limit)
		return nil
	})
	return rows, err
}

// Scan has the same bounds and ownership rules as Store.Scan.
func (v RecordView) Scan(namespace, after string, limit int) ([]Record, error) {
	if !validScan(namespace, after, limit) {
		return nil, ErrInvalid
	}
	return v.scan(namespace, after, limit), nil
}

func validScan(namespace, after string, limit int) bool {
	return validKey(namespace) && (after == "" || validKey(after)) && limit > 0
}

func (v RecordView) scan(namespace, after string, limit int) []Record {
	bucket := v.records.Bucket([]byte(namespace))
	if bucket == nil {
		return nil
	}
	cursor := bucket.Cursor()
	start := []byte(after)
	key, value := cursor.Seek(start)
	if key != nil && bytes.Equal(key, start) {
		key, value = cursor.Next()
	}
	var result []Record
	for key != nil {
		result = append(result, Record{Key: string(key), Value: bytes.Clone(value)})
		if len(result) == limit {
			break
		}
		key, value = cursor.Next()
	}
	return result
}

// Events returns ordered event copies from the same snapshot as the records.
func (v RecordView) Events(after uint64, limit int) []Event {
	cursor := v.events.Cursor()
	var result []Event
	for key, value := cursor.Seek(encodeNumber(after)); key != nil && len(result) < limit; key, value = cursor.Next() {
		id := binary.BigEndian.Uint64(key)
		if id > after {
			size := int(binary.BigEndian.Uint16(value))
			result = append(result, Event{id, string(value[2 : 2+size]), bytes.Clone(value[2+size:])})
		}
	}
	return result
}

// EventHead returns the latest ID ignoring derived events in the named namespace.
func (v RecordView) EventHead(derived string) uint64 {
	cursor := v.events.Cursor()
	for key, value := cursor.Last(); key != nil; key, value = cursor.Prev() {
		size := int(binary.BigEndian.Uint16(value))
		if string(value[2:2+size]) != derived {
			return binary.BigEndian.Uint64(key)
		}
	}
	return 0
}

// WriteFromView commits an event batch computed from the current writable
// snapshot. The callback must not perform I/O or use the Store directly.
func (s *Store) WriteFromView(prepare func(RecordView) ([]Change, []NewEvent, error)) error {
	return s.WriteFromViewContext(context.Background(), prepare)
}

// WriteFromViewContext can stop waiting for another Store writer. Cancellation
// before the batch is applied aborts the transaction.
func (s *Store) WriteFromViewContext(ctx context.Context, prepare func(RecordView) ([]Change, []NewEvent, error)) error {
	return s.writeFromView(ctx, prepare, true)
}

// MaterializeIndex rebuilds derived records in one namespace from a coherent
// store snapshot. The callback must not perform I/O or use the Store directly.
// An index summarizes existing evidence, so it does not append domain events.
func (s *Store) MaterializeIndex(namespace string, prepare func(RecordView) ([]Record, error)) error {
	return s.writeFromView(context.Background(), func(view RecordView) ([]Change, []NewEvent, error) {
		rows, err := prepare(view)
		changes := make([]Change, 0, len(rows))
		for _, row := range rows {
			changes = append(changes, Change{Namespace: namespace, Key: row.Key, Value: row.Value})
		}
		return changes, nil, err
	}, false)
}

func (s *Store) writeFromView(ctx context.Context, prepare func(RecordView) ([]Change, []NewEvent, error), requiresAudit bool) error {
	var rejected error
	err := s.write(ctx, func(tx *bolt.Tx) error {
		records := tx.Bucket([]byte(recordBucket))
		changes, events, err := prepare(RecordView{records: records, events: tx.Bucket([]byte(eventBucket))})
		if err != nil {
			rejected = err
			return err
		}
		if requiresAudit && len(changes) != 0 && len(events) == 0 {
			return ErrInvalid
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return applyBatch(tx, records, changes, events)
	})
	if rejected != nil {
		return rejected
	}
	if err != nil && err == ctx.Err() {
		return err
	}
	return transactionError(err)
}
