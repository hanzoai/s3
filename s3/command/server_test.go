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

func TestZapPortFlagsRegistered(t *testing.T) {
	cases := []struct {
		name      string
		cmd       *Command
		wantFlags []string
		banFlags  []string
	}{
		{
			name:      "server",
			cmd:       cmdServer,
			wantFlags: []string{"master.port.zap", "filer.port.zap", "volume.port.zap", "s3.port.zap", "s3.zap-edge.port"},
			banFlags:  []string{"master.port.grpc", "filer.port.grpc", "volume.port.grpc", "s3.port.grpc", "s3.zap-http.port"},
		},
		{
			name:      "mini",
			cmd:       cmdMini,
			wantFlags: []string{"master.port.zap", "filer.port.zap", "volume.port.zap", "s3.port.zap", "s3.zap-edge.port", "admin.port.zap"},
			banFlags:  []string{"master.port.grpc", "filer.port.grpc", "volume.port.grpc", "s3.port.grpc", "s3.zap-http.port", "admin.port.grpc"},
		},
		{
			name:      "master",
			cmd:       cmdMaster,
			wantFlags: []string{"port.zap"},
			banFlags:  []string{"port.grpc"},
		},
		{
			name:      "master.follower",
			cmd:       cmdMasterFollower,
			wantFlags: []string{"port.zap"},
			banFlags:  []string{"port.grpc"},
		},
		{
			name:      "volume",
			cmd:       cmdVolume,
			wantFlags: []string{"port.zap"},
			banFlags:  []string{"port.grpc"},
		},
		{
			name:      "filer",
			cmd:       cmdFiler,
			wantFlags: []string{"port.zap", "s3.port.zap", "s3.zap-edge.port"},
			banFlags:  []string{"port.grpc", "s3.port.grpc", "s3.zap-http.port"},
		},
		{
			name:      "s3",
			cmd:       cmdS3,
			wantFlags: []string{"port.zap"},
			banFlags:  []string{"port.grpc"},
		},
		{
			name:      "admin",
			cmd:       cmdAdmin,
			wantFlags: []string{"port.zap"},
			banFlags:  []string{"port.grpc"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range tc.wantFlags {
				if tc.cmd.Flag.Lookup(name) == nil {
					t.Errorf("%s: missing expected flag -%s", tc.name, name)
				}
			}
			for _, name := range tc.banFlags {
				if tc.cmd.Flag.Lookup(name) != nil {
					t.Errorf("%s: legacy gRPC flag -%s must not be registered", tc.name, name)
				}
			}
		})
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
