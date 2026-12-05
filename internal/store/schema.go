package store

import (
	"encoding/binary"
	"errors"
	"os"

	bolt "go.etcd.io/bbolt"
)

func (p location) initialize() error {
	name, err := p.stage(func(file *os.File) error {
		db, err := p.withName(file.Name()).openBolt(false, true)
		if err != nil {
			return err
		}
		return errors.Join(transactionError(db.Update(initializeSchema)), safeError(db.Close()))
	})
	if err != nil {
		return err
	}
	return p.publish(name, false)
}

func initializeSchema(tx *bolt.Tx) error {
	for _, name := range []string{metaBucket, recordBucket, eventBucket} {
		if _, err := tx.CreateBucket([]byte(name)); err != nil {
			return err
		}
	}
	return tx.Bucket([]byte(metaBucket)).Put([]byte(versionKey), encodeNumber(currentVersion))
}

func (p location) inspect() (uint64, error) {
	db, err := p.openBolt(true, false)
	if err != nil {
		return 0, err
	}
	var version uint64
	err = db.View(func(tx *bolt.Tx) error {
		// Check can report multiple defects. Drain it before closing the transaction.
		var physicalError error
		for range tx.Check() {
			physicalError = ErrCorrupt
		}
		if physicalError != nil {
			return physicalError
		}
		version, err = inspectSchema(tx)
		return err
	})
	return version, errors.Join(safeError(err), safeError(db.Close()))
}

func inspectSchema(tx *bolt.Tx) (uint64, error) {
	meta := tx.Bucket([]byte(metaBucket))
	if meta == nil {
		return 0, ErrCorrupt
	}
	raw := meta.Get([]byte(versionKey))
	if len(raw) != 8 {
		return 0, ErrCorrupt
	}
	version := binary.BigEndian.Uint64(raw)
	switch {
	case version == 0:
		return 0, ErrCorrupt
	case version > currentVersion:
		return 0, ErrVersion
	}

	records, log := tx.Bucket([]byte(recordBucket)), tx.Bucket([]byte(eventBucket))
	if records == nil || log == nil {
		return 0, ErrCorrupt
	}
	if err := records.ForEach(func(name, value []byte) error {
		if value != nil {
			return ErrCorrupt
		}
		return records.Bucket(name).ForEach(func(_, value []byte) error {
			if value == nil {
				return ErrCorrupt
			}
			return nil
		})
	}); err != nil {
		return 0, err
	}

	var last uint64
	if err := log.ForEach(func(key, value []byte) error {
		if len(key) != 8 || binary.BigEndian.Uint64(key) != last+1 || len(value) < 2 {
			return ErrCorrupt
		}
		size := int(binary.BigEndian.Uint16(value))
		if size == 0 || size > bolt.MaxKeySize || size > len(value)-2 {
			return ErrCorrupt
		}
		last++
		return nil
	}); err != nil {
		return 0, err
	}
	if version == currentVersion && log.Sequence() != last {
		return 0, ErrCorrupt
	}
	return version, nil
}

func (p location) writable(version uint64) (*bolt.DB, error) {
	db, err := p.openBolt(false, false)
	if err != nil {
		return nil, err
	}
	if err := upgrade(db, version); err != nil {
		return nil, errors.Join(transactionError(err), safeError(db.Close()))
	}
	return db, nil
}

func (p location) upgradeIfNeeded(version uint64) error {
	if version == currentVersion {
		return nil
	}
	db, err := p.writable(version)
	if err != nil {
		return err
	}
	return safeError(db.Close())
}

func upgrade(db *bolt.DB, version uint64) error {
	if version == 1 {
		return db.Update(upgradeV1)
	}
	return nil
}

func upgradeV1(tx *bolt.Tx) error {
	log := tx.Bucket([]byte(eventBucket))
	var sequence uint64
	if last, _ := log.Cursor().Last(); last != nil {
		sequence = binary.BigEndian.Uint64(last)
	}
	return errors.Join(log.SetSequence(sequence),
		tx.Bucket([]byte(metaBucket)).Put([]byte(versionKey), encodeNumber(currentVersion)))
}
