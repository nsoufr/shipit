package store

import (
	"bytes"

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
}

// ReadRecords runs read in a read-only transaction and returns its error.
// The callback must finish before starting a store mutation.
func (s *Store) ReadRecords(read func(RecordView) error) error {
	return safeError(s.db.View(func(tx *bolt.Tx) error {
		return read(RecordView{records: tx.Bucket([]byte(recordBucket))})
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

// WriteFromView commits an event batch computed from the current writable
// snapshot. The callback must not perform I/O or use the Store directly.
func (s *Store) WriteFromView(prepare func(RecordView) ([]Change, []NewEvent, error)) error {
	var rejected error
	err := s.db.Update(func(tx *bolt.Tx) error {
		records := tx.Bucket([]byte(recordBucket))
		changes, events, err := prepare(RecordView{records: records})
		if err != nil {
			rejected = err
			return err
		}
		if len(changes) != 0 && len(events) == 0 {
			return ErrInvalid
		}
		return applyBatch(tx, records, changes, events)
	})
	if rejected != nil {
		return rejected
	}
	return transactionError(err)
}
