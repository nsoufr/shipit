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

// Scan returns up to limit records in ascending bytewise key order, starting
// strictly after after. An empty after starts at the first key. Results own
// their values independently of the database.
func (s *Store) Scan(namespace, after string, limit int) ([]Record, error) {
	if !validKey(namespace) || (after != "" && !validKey(after)) || limit <= 0 {
		return nil, ErrInvalid
	}
	var result []Record
	err := s.db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(recordBucket)).Bucket([]byte(namespace))
		if bucket == nil {
			return nil
		}
		cursor := bucket.Cursor()
		start := []byte(after)
		key, value := cursor.Seek(start)
		if key != nil && bytes.Equal(key, start) {
			key, value = cursor.Next()
		}
		for key != nil {
			result = append(result, Record{Key: string(key), Value: bytes.Clone(value)})
			if len(result) == limit {
				break
			}
			key, value = cursor.Next()
		}
		return nil
	})
	return result, safeError(err)
}
