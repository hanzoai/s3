package luxdb

import (
	"context"
	"fmt"
	"math"
	"os"
	"testing"
	"time"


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

func TestZapdbConfigForMemoryLimit(t *testing.T) {
	unlimited := zapdbConfigForMemoryLimit(math.MaxInt64, nil)
	if unlimited.BlockCacheSize != 64<<20 || unlimited.IndexCacheSize != 32<<20 || unlimited.MemTableSize != 32<<20 || unlimited.NumMemtables != 2 || unlimited.NumCompactors != 2 || unlimited.ValueLogFileSize != 128<<20 {
		t.Fatalf("unexpected unlimited config: %+v", unlimited)
	}
	tight := zapdbConfigForMemoryLimit(256<<20, nil)
	if tight.BlockCacheSize != 32<<20 || tight.IndexCacheSize != 16<<20 || tight.MemTableSize != 8<<20 || tight.NumMemtables != 2 {
		t.Fatalf("unexpected 256MiB config: %+v", tight)
	}
	med := zapdbConfigForMemoryLimit(512<<20, nil)
	if med.BlockCacheSize != 64<<20 || med.IndexCacheSize != 32<<20 || med.MemTableSize != 16<<20 || med.NumMemtables != 2 {
		t.Fatalf("unexpected 512MiB config: %+v", med)
	}
	large := zapdbConfigForMemoryLimit(2400<<20, nil)
	if large.BlockCacheSize != 64<<20 || large.IndexCacheSize != 32<<20 || large.MemTableSize != 32<<20 || large.NumMemtables != 2 {
		t.Fatalf("unexpected 2400MiB config: %+v", large)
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
