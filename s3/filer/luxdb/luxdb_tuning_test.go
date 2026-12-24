package luxdb

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"hanzo.ai/s3/s3/filer"
	"hanzo.ai/s3/s3/util"
)

type mapConfig map[string]any

func (m mapConfig) GetString(key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}
func (m mapConfig) GetBool(key string) bool {
	if v, ok := m[key].(bool); ok {
		return v
	}
	return false
}
func (m mapConfig) GetInt(key string) int {
	if v, ok := m[key].(int); ok {
		return v
	}
	return 0
}
func (m mapConfig) GetStringSlice(key string) []string {
	if v, ok := m[key].([]string); ok {
		return v
	}
	return nil
}
func (m mapConfig) SetDefault(key string, value interface{}) {
	if _, exists := m[key]; !exists {
		m[key] = value
	}
}

func TestZapDBConfigBytesBoundedDefaults(t *testing.T) {
	raw, err := zapDBConfigBytes(nil)
	if err != nil {
		t.Fatalf("zapDBConfigBytes(default): %v", err)
	}
	var parsed struct {
		SyncWrites       *bool `json:"syncWrites"`
		NumCompactors    int   `json:"numCompactors"`
		NumMemtables     int   `json:"numMemtables"`
		MemTableSize     int64 `json:"memTableSize"`
		BlockCacheSize   int64 `json:"blockCacheSize"`
		IndexCacheSize   int64 `json:"indexCacheSize"`
		ValueLogFileSize int64 `json:"valueLogFileSize"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed.SyncWrites != nil {
		t.Fatalf("SyncWrites = %v, want nil (leave backend default)", *parsed.SyncWrites)
	}
	if parsed.NumCompactors != 2 {
		t.Fatalf("NumCompactors = %d, want 2", parsed.NumCompactors)
	}
	if parsed.NumMemtables != 2 {
		t.Fatalf("NumMemtables = %d, want 2", parsed.NumMemtables)
	}
	if parsed.MemTableSize != 32<<20 {
		t.Fatalf("MemTableSize = %d, want 32 MiB", parsed.MemTableSize)
	}
	if parsed.BlockCacheSize != 64<<20 {
		t.Fatalf("BlockCacheSize = %d, want 64 MiB", parsed.BlockCacheSize)
	}
	if parsed.IndexCacheSize != 32<<20 {
		t.Fatalf("IndexCacheSize = %d, want 32 MiB", parsed.IndexCacheSize)
	}
	if parsed.ValueLogFileSize != 128<<20 {
		t.Fatalf("ValueLogFileSize = %d, want 128 MiB", parsed.ValueLogFileSize)
	}

	// Verify Initialize opens zapdb cleanly with bounded ceilings and round-trips entries.
	store := &LuxDBStore{}
	cfg := mapConfig{
		"luxdb.backend":    "zapdb",
		"luxdb.dir":        t.TempDir(),
		"luxdb.syncWrites": "false",
	}
	if err := store.Initialize(cfg, "luxdb."); err != nil {
		t.Fatalf("Initialize bounded zapdb: %v", err)
	}
	defer store.Shutdown()

	ctx := context.Background()
	entry := &filer.Entry{
		FullPath: util.NewFullPath("/buckets/test", "tuned.bin"),
		Attr:     filer.Attr{Mtime: time.Now(), Crtime: time.Now(), Mode: 0o644},
		Content:  []byte("bounded-cache-ok"),
	}
	if err := store.InsertEntry(ctx, entry); err != nil {
		t.Fatalf("InsertEntry: %v", err)
	}
	got, err := store.FindEntry(ctx, entry.FullPath)
	if err != nil {
		t.Fatalf("FindEntry: %v", err)
	}
	if string(got.Content) != "bounded-cache-ok" {
		t.Fatalf("got content %q, want bounded-cache-ok", got.Content)
	}
}
