// Package luxdb implements the filer metadata store over luxfi/database, the
// lux-canonical key-value abstraction. The backend is selectable: "zapdb"
// (default, ZAP-native), "pebble", or "leveldb". The key encoding is
// byte-identical to the historical leveldb store so on-disk layout matches.
package luxdb

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"lux.network/database"
	"lux.network/database/factory"
	log "lux.network/log"

	"hanzo.ai/s3/s3/filer"
	"hanzo.ai/s3/s3/glog"
	"hanzo.ai/s3/s3/pb/filer_pb"
	s3_util "hanzo.ai/s3/s3/util"
)

const (
	DIR_FILE_SEPARATOR = byte(0x00)

	// defaultBackend is the canonical metadata backend: ZAP-native zapdb.
	defaultBackend = "zapdb"
)

var (
	_ = filer.FilerStore(&LuxDBStore{})
	_ = filer.Debuggable(&LuxDBStore{})
)

func init() {
	filer.Stores = append(filer.Stores, &LuxDBStore{})
}

// LuxDBStore is a filer.FilerStore backed by a luxfi/database.Database.
type LuxDBStore struct {
	db database.Database
	gc groupCommitter
}

func (store *LuxDBStore) GetName() string {
	return "luxdb"
}

// zapdbTuning holds optional positive integer overrides for zapdb sizing knobs
// read from [luxdb] in filer.toml (or S3_LUXDB_* environment variables).
// Zero or negative values preserve the existing filer-tuned defaults.
type zapdbTuning struct {
	BlockCacheSize int64
	IndexCacheSize int64
	MemTableSize   int64
	NumMemtables   int
	NumCompactors  int
}

func (store *LuxDBStore) Initialize(configuration s3_util.Configuration, prefix string) (err error) {
	dir := configuration.GetString(prefix + "dir")
	backend := configuration.GetString(prefix + "backend")
	tuning := zapdbTuning{
		BlockCacheSize: int64(configuration.GetInt(prefix + "blockCacheSize")),
		IndexCacheSize: int64(configuration.GetInt(prefix + "indexCacheSize")),
		MemTableSize:   int64(configuration.GetInt(prefix + "memTableSize")),
		NumMemtables:   configuration.GetInt(prefix + "numMemtables"),
		NumCompactors:  configuration.GetInt(prefix + "numCompactors"),
	}
	// Read as a STRING, not GetBool: the Configuration interface has no IsSet,
	// so a bool cannot distinguish "absent" from "explicitly false" — the exact
	// confusion that made this knob one-way in the backend. "" means leave the
	// backend default alone.
	return store.initializeWithTuning(backend, dir, configuration.GetString(prefix+"syncWrites"), tuning)
}

func (store *LuxDBStore) initialize(backend, dir, syncWrites string) (err error) {
	return store.initializeWithTuning(backend, dir, syncWrites, zapdbTuning{})
}

func buildZapDBConfig(syncWritesVal *bool, tuning zapdbTuning) ([]byte, error) {
	// Bound zapdb's blockchain-sized defaults (5×64 MiB memtables, 256 MiB
	// block cache, 100 MiB index cache, 1 GiB vlog) to filer-appropriate
	// ceilings while leaving syncWrites untouched unless explicitly configured.
	// Optional positive integer overrides from [luxdb] take precedence.
	cfg := struct {
		SyncWrites       *bool `json:"syncWrites,omitempty"`
		NumCompactors    int   `json:"numCompactors,omitempty"`
		NumMemtables     int   `json:"numMemtables"`
		MemTableSize     int64 `json:"memTableSize"`
		BlockCacheSize   int64 `json:"blockCacheSize"`
		IndexCacheSize   int64 `json:"indexCacheSize"`
		ValueLogFileSize int64 `json:"valueLogFileSize"`
	}{
		SyncWrites:       syncWritesVal,
		NumMemtables:     3,
		MemTableSize:     32 << 20,
		BlockCacheSize:   128 << 20,
		IndexCacheSize:   64 << 20,
		ValueLogFileSize: 256 << 20,
	}
	if tuning.BlockCacheSize > 0 {
		cfg.BlockCacheSize = tuning.BlockCacheSize
	}
	if tuning.IndexCacheSize > 0 {
		cfg.IndexCacheSize = tuning.IndexCacheSize
	}
	if tuning.MemTableSize > 0 {
		cfg.MemTableSize = tuning.MemTableSize
	}
	if tuning.NumMemtables > 0 {
		cfg.NumMemtables = tuning.NumMemtables
	}
	if tuning.NumCompactors > 0 {
		cfg.NumCompactors = tuning.NumCompactors
	}
	return json.Marshal(cfg)
}

func (store *LuxDBStore) initializeWithTuning(backend, dir, syncWrites string, tuning zapdbTuning) (err error) {
	if backend == "" {
		backend = defaultBackend
	}
	// "pebble" is the operator-facing alias for the luxfi/database "pebbledb"
	// backend name.
	if backend == "pebble" {
		backend = "pebbledb"
	}

	glog.V(0).Infof("filer luxdb store: backend=%s dir=%s", backend, dir)
	os.MkdirAll(dir, 0755)
	if err := s3_util.TestFolderWritable(dir); err != nil {
		return fmt.Errorf("check luxdb folder %s writable: %s", dir, err)
	}

	// Durability knob, off the hot path but decisive for it. The backend fsyncs
	// every commit by default, which is correct and is what we keep unless an
	// operator says otherwise — but on network-attached storage that fsync is
	// the dominant cost of metadata work. Measured on this filer: a single
	// metadata create is 11.39 ms on a cloud block volume against 1.41 ms for
	// the same binary on tmpfs, so the setting is worth an order of magnitude
	// to a deployment that can accept losing the last writes on a host crash.
	//
	// Passing nil config here is what made it unreachable, so an operator could
	// set filer.toml's syncWrites and nothing happened.
	var syncWritesVal *bool
	switch strings.ToLower(strings.TrimSpace(syncWrites)) {
	case "false", "0", "off", "no":
		v := false
		syncWritesVal = &v
		glog.V(0).Infof("filer luxdb store: syncWrites=false (durability relaxed by config)")
	case "true", "1", "on", "yes":
		v := true
		syncWritesVal = &v
	case "":
		// unset: keep the backend default
	default:
		return fmt.Errorf("filer luxdb: invalid syncWrites %q (want true or false)", syncWrites)
	}

	var cfgJSON []byte
	if backend == "zapdb" {
		cfgJSON, err = buildZapDBConfig(syncWritesVal, tuning)
		if err != nil {
			return fmt.Errorf("marshal zapdb config: %w", err)
		}
	} else if syncWritesVal != nil {
		if *syncWritesVal {
			cfgJSON = []byte(`{"syncWrites": true}`)
		} else {
			cfgJSON = []byte(`{"syncWrites": false}`)
		}
	}

	// factory.New(name, dbPath, readOnly, config, gatherer, logger, metricsPrefix, meterDBRegName).
	// zapdb is always registered (default); pebbledb/leveldb register under
	// their build tags. A nil gatherer/logger keeps the store metric-free and
	// silent, matching the embedded single-process filer use.
	db, err := factory.New(backend, dir, false, cfgJSON, nil, log.Noop(), "", "")
	if err != nil {
		return fmt.Errorf("open luxdb backend %q at %s: %w", backend, dir, err)
	}
	store.db = db
	return nil
}

func (store *LuxDBStore) BeginTransaction(ctx context.Context) (context.Context, error) {
	return ctx, nil
}
func (store *LuxDBStore) CommitTransaction(ctx context.Context) error {
	return nil
}
func (store *LuxDBStore) RollbackTransaction(ctx context.Context) error {
	return nil
}

func (store *LuxDBStore) InsertEntry(ctx context.Context, entry *filer.Entry) (err error) {
	key := genKey(entry.DirAndName())

	value, err := entry.EncodeAttributesAndChunks()
	if err != nil {
		return fmt.Errorf("encoding %s %+v: %v", entry.FullPath, entry.Attr, err)
	}

	if len(entry.GetChunks()) > filer.CountEntryChunksForGzip {
		value = s3_util.MaybeGzipData(value)
	}

	if err = store.gc.submit(store.db, gcOp{key: key, value: value}); err != nil {
		return fmt.Errorf("persisting %s : %v", entry.FullPath, err)
	}

	return nil
}

func (store *LuxDBStore) UpdateEntry(ctx context.Context, entry *filer.Entry) (err error) {
	return store.InsertEntry(ctx, entry)
}

// BatchInsertEntries inserts multiple entries in a single batch write. This is
// more efficient than inserting entries one by one as it reduces the number of
// write operations and syncs to disk.
func (store *LuxDBStore) BatchInsertEntries(ctx context.Context, entries []*filer.Entry) error {
	if len(entries) == 0 {
		return nil
	}

	batch := store.db.NewBatch()

	for _, entry := range entries {
		key := genKey(entry.DirAndName())

		value, err := entry.EncodeAttributesAndChunks()
		if err != nil {
			return fmt.Errorf("encoding %s %+v: %w", entry.FullPath, entry.Attr, err)
		}

		if len(entry.GetChunks()) > filer.CountEntryChunksForGzip {
			value = s3_util.MaybeGzipData(value)
		}

		if err := batch.Put(key, value); err != nil {
			return fmt.Errorf("batch put %s: %w", entry.FullPath, err)
		}
	}

	if err := batch.Write(); err != nil {
		return fmt.Errorf("batch write: %w", err)
	}

	return nil
}

func (store *LuxDBStore) FindEntry(ctx context.Context, fullpath s3_util.FullPath) (entry *filer.Entry, err error) {
	key := genKey(fullpath.DirAndName())

	data, err := store.db.Get(key)

	if err == database.ErrNotFound {
		return nil, filer_pb.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get %s : %v", fullpath, err)
	}

	entry = &filer.Entry{
		FullPath: fullpath,
	}
	err = entry.DecodeAttributesAndChunks(s3_util.MaybeDecompressData(data))
	if err != nil {
		return entry, fmt.Errorf("decode %s : %v", entry.FullPath, err)
	}

	return entry, nil
}

func (store *LuxDBStore) DeleteEntry(ctx context.Context, fullpath s3_util.FullPath) (err error) {
	key := genKey(fullpath.DirAndName())

	if err = store.gc.submit(store.db, gcOp{key: key, del: true}); err != nil {
		return fmt.Errorf("delete %s : %v", fullpath, err)
	}

	return nil
}

func (store *LuxDBStore) DeleteFolderChildren(ctx context.Context, fullpath s3_util.FullPath) (err error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	batch := store.db.NewBatch()

	directoryPrefix := genDirectoryKeyPrefix(fullpath, "")
	iter := store.db.NewIteratorWithStart(directoryPrefix)
	defer iter.Release()
	for iter.Next() {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		key := iter.Key()
		if !bytes.HasPrefix(key, directoryPrefix) {
			break
		}
		fileName := getNameFromKey(key)
		if fileName == "" {
			continue
		}
		if err := batch.Delete(genKey(string(fullpath), fileName)); err != nil {
			return fmt.Errorf("batch delete %s : %v", fullpath, err)
		}
	}
	if err := iter.Error(); err != nil {
		return fmt.Errorf("iterate %s : %v", fullpath, err)
	}

	if err = batch.Write(); err != nil {
		return fmt.Errorf("delete %s : %v", fullpath, err)
	}

	return nil
}

func (store *LuxDBStore) ListDirectoryEntries(ctx context.Context, dirPath s3_util.FullPath, startFileName string, includeStartFile bool, limit int64, eachEntryFunc filer.ListEachEntryFunc) (lastFileName string, err error) {
	return store.ListDirectoryPrefixedEntries(ctx, dirPath, startFileName, includeStartFile, limit, "", eachEntryFunc)
}

func (store *LuxDBStore) ListDirectoryPrefixedEntries(ctx context.Context, dirPath s3_util.FullPath, startFileName string, includeStartFile bool, limit int64, prefix string, eachEntryFunc filer.ListEachEntryFunc) (lastFileName string, err error) {
	if ctx != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
	}

	directoryPrefix := genDirectoryKeyPrefix(dirPath, prefix)
	lastFileStart := directoryPrefix
	if startFileName != "" {
		lastFileStart = genDirectoryKeyPrefix(dirPath, startFileName)
	}

	iter := store.db.NewIteratorWithStart(lastFileStart)
	defer iter.Release()
	for iter.Next() {
		if ctx != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
				break
			}
		}
		key := iter.Key()
		if !bytes.HasPrefix(key, directoryPrefix) {
			break
		}
		fileName := getNameFromKey(key)
		if fileName == "" {
			continue
		}
		if fileName == startFileName && !includeStartFile {
			continue
		}
		limit--
		if limit < 0 {
			break
		}
		lastFileName = fileName
		entry := &filer.Entry{
			FullPath: s3_util.NewFullPath(string(dirPath), fileName),
		}
		if decodeErr := entry.DecodeAttributesAndChunks(s3_util.MaybeDecompressData(iter.Value())); decodeErr != nil {
			err = decodeErr
			glog.V(0).InfofCtx(ctx, "list %s : %v", entry.FullPath, err)
			break
		}

		resEachEntryFunc, resEachEntryFuncErr := eachEntryFunc(entry)
		if resEachEntryFuncErr != nil {
			err = fmt.Errorf("failed to process eachEntryFunc: %w", resEachEntryFuncErr)
			break
		}

		if !resEachEntryFunc {
			break
		}
	}
	if err == nil {
		if iterErr := iter.Error(); iterErr != nil {
			err = fmt.Errorf("iterate %s : %v", dirPath, iterErr)
		}
	}

	return lastFileName, err
}

func genKey(dirPath, fileName string) []byte {
	key := make([]byte, len(dirPath)+1+len(fileName))
	copy(key, dirPath)
	key[len(dirPath)] = DIR_FILE_SEPARATOR
	copy(key[len(dirPath)+1:], fileName)
	return key
}

func genDirectoryKeyPrefix(fullpath s3_util.FullPath, startFileName string) (keyPrefix []byte) {
	keyPrefix = []byte(string(fullpath))
	keyPrefix = append(keyPrefix, DIR_FILE_SEPARATOR)
	if len(startFileName) > 0 {
		keyPrefix = append(keyPrefix, []byte(startFileName)...)
	}
	return keyPrefix
}

func getNameFromKey(key []byte) string {

	sepIndex := len(key) - 1
	for sepIndex >= 0 && key[sepIndex] != DIR_FILE_SEPARATOR {
		sepIndex--
	}

	return string(key[sepIndex+1:])
}

func (store *LuxDBStore) Shutdown() {
	if store.db != nil {
		store.db.Close()
	}
}

func (store *LuxDBStore) Debug(writer io.Writer) {
	iter := store.db.NewIterator()
	for iter.Next() {
		key := iter.Key()
		fullName := bytes.Replace(key, []byte{DIR_FILE_SEPARATOR}, []byte{' '}, 1)
		fmt.Fprintf(writer, "%v\n", string(fullName))
	}
	iter.Release()
}
