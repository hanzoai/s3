package command

import (
	"os"
	"path/filepath"
	"testing"
)

func TestServerFilerDefaultStoreDirFlagRegistered(t *testing.T) {
	f := cmdServer.Flag.Lookup("filer.defaultStoreDir")
	if f == nil {
		t.Fatal("cmdServer missing -filer.defaultStoreDir flag")
	}
	if filerOptions.defaultLevelDbDirectory == nil {
		t.Fatal("filerOptions.defaultLevelDbDirectory pointer is nil")
	}
}

func TestResolveServerFilerStoreDir(t *testing.T) {
	if got := resolveServerFilerStoreDir("", "/data/s3/master-sts"); got != "/data/s3/master-sts" {
		t.Fatalf("empty configured dir: got %q, want %q", got, "/data/s3/master-sts")
	}
	if got := resolveServerFilerStoreDir("   ", "/data/s3/master-sts"); got != "/data/s3/master-sts" {
		t.Fatalf("whitespace configured dir: got %q, want %q", got, "/data/s3/master-sts")
	}
	if got := resolveServerFilerStoreDir("/archive-s3/filer", "/archive-s3/master"); got != "/archive-s3/filer" {
		t.Fatalf("explicit configured dir: got %q, want %q", got, "/archive-s3/filer")
	}
}

func TestEnsureServerDirsCreatesMissingAndPreservesExisting(t *testing.T) {
	base := t.TempDir()
	masterDir := filepath.Join(base, "master-sts")
	volDir := filepath.Join(base, "vol")
	filerDir := filepath.Join(base, "filer")

	// Pre-populate one directory with a sentinel file to verify idempotency.
	if err := os.MkdirAll(filerDir, 0o755); err != nil {
		t.Fatalf("mkdir filerDir: %v", err)
	}
	sentinel := filepath.Join(filerDir, "sentinel")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}

	if err := ensureServerDirs(masterDir, []string{volDir}, filerDir, true, true, true); err != nil {
		t.Fatalf("ensureServerDirs: %v", err)
	}

	for _, d := range []string{masterDir, volDir, filerDir} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatalf("expected dir %s to exist: %v", d, err)
		}
		if !fi.IsDir() {
			t.Fatalf("expected %s to be a directory", d)
		}
	}
	data, err := os.ReadFile(sentinel)
	if err != nil || string(data) != "keep" {
		t.Fatalf("sentinel file altered: data=%q err=%v", string(data), err)
	}
}
