package needle_map

import (
	"fmt"
	"io"
	"os"

	zapdb "lux.network/zapdb"
	"lux.network/zapdb/options"

	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/storage/idx"
	. "hanzo.ai/s3/s3/storage/types"
)

// MemDb is an in-memory sorted needle map backed by native zapdb.
type MemDb struct {
	db *zapdb.DB
}

func NewMemDb() *MemDb {
	opts := zapdb.DefaultOptions("").
		WithInMemory(true).
		WithCompression(options.None).
		WithBlockCacheSize(0).
		WithMemTableSize(2 << 20).
		WithNumMemtables(2).
		WithNumCompactors(2).
		WithValueThreshold(256).
		WithMetricsEnabled(false).
		WithDetectConflicts(false).
		WithLogger(nil)

	db, err := zapdb.Open(opts)
	if err != nil {
		glog.V(0).Infof("MemDb fails to open: %v", err)
		return nil
	}

	return &MemDb{db: db}
}

func (cm *MemDb) Set(key NeedleId, offset Offset, size Size) error {
	raw := ToBytes(key, offset, size)
	err := cm.db.Update(func(txn *zapdb.Txn) error {
		return txn.Set(raw[0:NeedleIdSize], raw[NeedleIdSize:NeedleIdSize+OffsetSize+SizeSize])
	})
	if err != nil {
		return fmt.Errorf("failed to write temp zapdb: %w", err)
	}
	return nil
}

func (cm *MemDb) Delete(key NeedleId) error {
	keyBytes := make([]byte, NeedleIdSize)
	NeedleIdToBytes(keyBytes, key)
	return cm.db.Update(func(txn *zapdb.Txn) error {
		return txn.Delete(keyBytes)
	})
}

func (cm *MemDb) Get(key NeedleId) (*NeedleValue, bool) {
	keyBytes := make([]byte, NeedleIdSize)
	NeedleIdToBytes(keyBytes[0:NeedleIdSize], key)
	var val *NeedleValue
	err := cm.db.View(func(txn *zapdb.Txn) error {
		item, err := txn.Get(keyBytes)
		if err != nil {
			return err
		}
		return item.Value(func(data []byte) error {
			if len(data) != OffsetSize+SizeSize {
				return nil
			}
			val = &NeedleValue{
				Key:    key,
				Offset: BytesToOffset(data[0:OffsetSize]),
				Size:   BytesToSize(data[OffsetSize : OffsetSize+SizeSize]),
			}
			return nil
		})
	})
	if err != nil || val == nil {
		return nil, false
	}
	return val, true
}

// doVisit decodes an iterator item and invokes visit, returning any error.
func doVisit(item *zapdb.Item, visit func(NeedleValue) error) error {
	key := BytesToNeedleId(item.Key())
	var needle NeedleValue
	var valid bool
	if err := item.Value(func(data []byte) error {
		if len(data) != OffsetSize+SizeSize {
			return nil
		}
		needle = NeedleValue{
			Key:    key,
			Offset: BytesToOffset(data[0:OffsetSize]),
			Size:   BytesToSize(data[OffsetSize : OffsetSize+SizeSize]),
		}
		valid = true
		return nil
	}); err != nil {
		return err
	}
	if !valid {
		return nil
	}
	return visit(needle)
}

func (cm *MemDb) AscendingVisit(visit func(NeedleValue) error) error {
	return cm.db.View(func(txn *zapdb.Txn) error {
		opts := zapdb.DefaultIteratorOptions
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if err := doVisit(it.Item(), visit); err != nil {
				return err
			}
		}
		return nil
	})
}

func (cm *MemDb) DescendingVisit(visit func(NeedleValue) error) error {
	return cm.db.View(func(txn *zapdb.Txn) error {
		opts := zapdb.DefaultIteratorOptions
		opts.Reverse = true
		opts.PrefetchValues = true
		it := txn.NewIterator(opts)
		defer it.Close()
		for it.Rewind(); it.Valid(); it.Next() {
			if err := doVisit(it.Item(), visit); err != nil {
				return err
			}
		}
		return nil
	})
}

func (cm *MemDb) SaveToIdx(idxName string) (ret error) {
	idxFile, err := os.OpenFile(idxName, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0644)
	if err != nil {
		return
	}
	defer func() {
		// The .cpx generated here is renamed to .idx at commit, so a discarded
		// fsync or close error could leave a partially-written index after a crash.
		if syncErr := idxFile.Sync(); syncErr != nil && ret == nil {
			ret = syncErr
		}
		if closeErr := idxFile.Close(); closeErr != nil && ret == nil {
			ret = closeErr
		}
	}()

	return cm.AscendingVisit(func(value NeedleValue) error {
		if value.Offset.IsZero() || value.Size.IsDeleted() {
			return nil
		}
		_, err := idxFile.Write(value.ToBytes())
		return err
	})
}

func (cm *MemDb) LoadFromIdx(idxName string) (ret error) {
	idxFile, err := os.OpenFile(idxName, os.O_RDONLY, 0644)
	if err != nil {
		return
	}
	defer idxFile.Close()

	return cm.LoadFromReaderAt(idxFile)
}

func (cm *MemDb) LoadFromReaderAt(readerAt io.ReaderAt) (ret error) {
	return cm.LoadFilterFromReaderAt(readerAt, true, true)
}

func (cm *MemDb) LoadFilterFromReaderAt(readerAt io.ReaderAt, isFilterOffsetZero bool, isFilterDeleted bool) (ret error) {
	return idx.WalkIndexFile(readerAt, 0, func(key NeedleId, offset Offset, size Size) error {
		if (isFilterOffsetZero && offset.IsZero()) || (isFilterDeleted && size.IsDeleted()) {
			return cm.Delete(key)
		}
		return cm.Set(key, offset, size)
	})
}

func (cm *MemDb) Close() {
	if cm.db != nil {
		cm.db.Close()
	}
}
