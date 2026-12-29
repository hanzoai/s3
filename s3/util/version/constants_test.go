package version

import (
	"os"
	"testing"

	"hanzo.ai/s3/s3/util"
)

func TestBuildIdentity(t *testing.T) {
	number := os.Getenv("S3_TEST_BUILD_VERSION")
	if number == "" {
		number = VERSION_NUMBER
	}
	commit := os.Getenv("S3_TEST_BUILD_REVISION")
	if commit == "" {
		commit = COMMIT
	}
	want := util.SizeLimit + " " + number + " " + commit
	if VERSION_NUMBER != number || Version() != want {
		t.Fatalf("build identity %q, want %q", Version(), want)
	}
}
