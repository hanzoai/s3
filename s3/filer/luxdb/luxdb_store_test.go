package luxdb

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/spf13/viper"

	"hanzo.ai/s3/s3/filer"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/util"
)

func TestCreateAndFind(t *testing.T) {
	testFiler := filer.NewFiler(pb.ServerDiscovery{}, pb.DialOption{}, "", "", "", "", "", 255, nil)
	dir := t.TempDir()
	store := &LuxDBStore{}
	if err := store.initialize("zapdb", dir, ""); err != nil {
		t.Fatalf("init store: %v", err)
	}
	testFiler.SetStore(store)

	fullpath := util.FullPath("/home/chris/this/is/one/file1.jpg")

	ctx := context.Background()

	entry1 := &filer.Entry{
		FullPath: fullpath,
		Attr: filer.Attr{
			Mode: 0440,
			Uid:  1234,
			Gid:  5678,
		},
	}

	if err := testFiler.CreateEntry(ctx, entry1, nil, false, false, nil, false, testFiler.MaxFilenameLength); err != nil {
		t.Errorf("create entry %v: %v", entry1.FullPath, err)
		return
	}

	entry, err := testFiler.FindEntry(ctx, fullpath)

	if err != nil {
		t.Errorf("find entry: %v", err)
		return
	}

	if entry.FullPath != entry1.FullPath {
		t.Errorf("find wrong entry: %v", entry.FullPath)
		return
	}

	// checking one upper directory
	entries, _, _ := testFiler.ListDirectoryEntries(ctx, util.FullPath("/home/chris/this/is/one"), "", false, 100, "", "", "")
	if len(entries) != 1 {
		t.Errorf("list entries count: %v", len(entries))
		return
	}

	// checking one upper directory
	entries, _, _ = testFiler.ListDirectoryEntries(ctx, util.FullPath("/"), "", false, 100, "", "", "")
	if len(entries) != 1 {
		t.Errorf("list entries count: %v", len(entries))
		return
	}

}

func TestEmptyRoot(t *testing.T) {
	testFiler := filer.NewFiler(pb.ServerDiscovery{}, pb.DialOption{}, "", "", "", "", "", 255, nil)
	dir := t.TempDir()
	store := &LuxDBStore{}
	if err := store.initialize("zapdb", dir, ""); err != nil {
		t.Fatalf("init store: %v", err)
	}
	testFiler.SetStore(store)

	ctx := context.Background()

	// checking one upper directory
	entries, _, err := testFiler.ListDirectoryEntries(ctx, util.FullPath("/"), "", false, 100, "", "", "")
	if err != nil {
		t.Errorf("list entries: %v", err)
		return
	}
	if len(entries) != 0 {
		t.Errorf("list entries count: %v", len(entries))
		return
	}

}

func BenchmarkInsertEntry(b *testing.B) {
	testFiler := filer.NewFiler(pb.ServerDiscovery{}, pb.DialOption{}, "", "", "", "", "", 255, nil)
	dir := b.TempDir()
	store := &LuxDBStore{}
	if err := store.initialize("zapdb", dir, ""); err != nil {
		b.Fatalf("init store: %v", err)
	}
	testFiler.SetStore(store)

	ctx := context.Background()

	b.ReportAllocs()

	for i := 0; i < b.N; i++ {
		entry := &filer.Entry{
			FullPath: util.FullPath(fmt.Sprintf("/file%d.txt", i)),
			Attr: filer.Attr{
				Crtime: time.Now(),
				Mtime:  time.Now(),
				Mode:   os.FileMode(0644),
			},
		}
		store.InsertEntry(ctx, entry)
	}
}

func TestBuildZapDBConfigDefaults(t *testing.T) {
	raw, err := buildZapDBConfig(nil, zapdbTuning{})
	if err != nil {
		t.Fatalf("buildZapDBConfig default: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal default config: %v", err)
	}
	if _, ok := got["syncWrites"]; ok {
		t.Errorf("expected syncWrites omitted when nil, got %v", got["syncWrites"])
	}
	if _, ok := got["numCompactors"]; ok {
		t.Errorf("expected numCompactors omitted when unset, got %v", got["numCompactors"])
	}
	want := map[string]float64{
		"numMemtables":     3,
		"memTableSize":     32 << 20,
		"blockCacheSize":   128 << 20,
		"indexCacheSize":   64 << 20,
		"valueLogFileSize": 256 << 20,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("default %s = %v, want %v", k, got[k], w)
		}
	}

	// Non-positive values must also leave existing defaults untouched.
	rawNeg, err := buildZapDBConfig(nil, zapdbTuning{
		BlockCacheSize: -1,
		IndexCacheSize: 0,
		MemTableSize:   -1024,
		NumMemtables:   -2,
		NumCompactors:  0,
	})
	if err != nil {
		t.Fatalf("buildZapDBConfig non-positive: %v", err)
	}
	if string(rawNeg) != string(raw) {
		t.Errorf("non-positive overrides altered default JSON:\ngot:  %s\nwant: %s", rawNeg, raw)
	}
}

func TestBuildZapDBConfigOverrides(t *testing.T) {
	syncFalse := false
	raw, err := buildZapDBConfig(&syncFalse, zapdbTuning{
		BlockCacheSize: 16 << 20,
		IndexCacheSize: 8 << 20,
		MemTableSize:   8 << 20,
		NumMemtables:   2,
		NumCompactors:  2,
	})
	if err != nil {
		t.Fatalf("buildZapDBConfig overrides: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal override config: %v", err)
	}
	if v, ok := got["syncWrites"].(bool); !ok || v {
		t.Errorf("syncWrites = %v, want false", got["syncWrites"])
	}
	want := map[string]float64{
		"blockCacheSize":   16 << 20,
		"indexCacheSize":   8 << 20,
		"memTableSize":     8 << 20,
		"numMemtables":     2,
		"numCompactors":    2,
		"valueLogFileSize": 256 << 20,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("override %s = %v, want %v", k, got[k], w)
		}
	}
}

func TestInitializeZapDBConfigTuning(t *testing.T) {
	ctx := context.Background()

	t.Run("defaults", func(t *testing.T) {
		v := viper.New()
		v.Set("luxdb.dir", t.TempDir())
		v.Set("luxdb.backend", "zapdb")

		store := &LuxDBStore{}
		if err := store.Initialize(v, "luxdb."); err != nil {
			t.Fatalf("Initialize default: %v", err)
		}
		defer store.Shutdown()

		p := util.FullPath("/default/entry.txt")
		if err := store.InsertEntry(ctx, &filer.Entry{FullPath: p, Attr: filer.Attr{Mode: 0644}}); err != nil {
			t.Fatalf("InsertEntry: %v", err)
		}
		if _, err := store.FindEntry(ctx, p); err != nil {
			t.Fatalf("FindEntry: %v", err)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		v := viper.New()
		v.Set("luxdb.dir", t.TempDir())
		v.Set("luxdb.backend", "zapdb")
		v.Set("luxdb.syncWrites", "false")
		v.Set("luxdb.blockCacheSize", 16<<20)
		v.Set("luxdb.indexCacheSize", 8<<20)
		v.Set("luxdb.memTableSize", 8<<20)
		v.Set("luxdb.numMemtables", 2)
		v.Set("luxdb.numCompactors", 2)

		store := &LuxDBStore{}
		if err := store.Initialize(v, "luxdb."); err != nil {
			t.Fatalf("Initialize with overrides: %v", err)
		}
		defer store.Shutdown()

		p := util.FullPath("/tuned/entry.txt")
		if err := store.InsertEntry(ctx, &filer.Entry{FullPath: p, Attr: filer.Attr{Mode: 0644}}); err != nil {
			t.Fatalf("InsertEntry: %v", err)
		}
		if _, err := store.FindEntry(ctx, p); err != nil {
			t.Fatalf("FindEntry: %v", err)
		}
	})
}
