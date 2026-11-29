package s3api

import (
	"net/http/httptest"
	"testing"

	"github.com/hanzoai/s3/s3/pb/filer_pb"
)

func TestParseAndValidateRangeRejectsMalformedOffsets(t *testing.T) {
	for _, rangeHeader := range []string{"bytes=abc-2", "bytes=1-def"} {
		t.Run(rangeHeader, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/bucket/object", nil)
			r.Header.Set("Range", rangeHeader)
			w := httptest.NewRecorder()

			_, _, isRange, err := (&S3ApiServer{}).parseAndValidateRange(
				w, r, &filer_pb.Entry{}, 10, "bucket", "object")
			if err == nil || isRange {
				t.Fatalf("malformed range %q was accepted", rangeHeader)
			}
			if w.Code != 416 {
				t.Fatalf("status = %d, want 416", w.Code)
			}
			if got := w.Header().Get("Content-Range"); got != "bytes */10" {
				t.Fatalf("Content-Range = %q, want bytes */10", got)
			}
		})
	}
}
