package store

import bolt "go.etcd.io/bbolt"

// SwapFixtureEventSequence injects a fault into an already open fixture.
func SwapFixtureEventSequence(s *Store, next uint64) (uint64, error) {
	var previous uint64
	err := s.db.Update(func(tx *bolt.Tx) error {
		events := tx.Bucket([]byte(eventBucket))
		previous = events.Sequence()
		return events.SetSequence(next)
	})
	return previous, err
}
