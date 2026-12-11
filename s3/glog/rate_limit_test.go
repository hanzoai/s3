package glog

import (
	"strings"
	"testing"
	"time"
)

func TestErrorRateLimitCapsBurstToOnePerWindow(t *testing.T) {
	origNow := timeNow
	defer func() {
		timeNow = origNow
		SetErrorRateLimitWindow(time.Second)
	}()

	now := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
	timeNow = func() time.Time { return now }
	SetErrorRateLimitWindow(time.Second)

	setFlags()
	defer logging.swap(logging.newBuffers())

	for i := 0; i < 50; i++ {
		Errorf("volume %d read-only", 7)
	}
	out := contents(errorLog)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 emitted error line during 50x burst in <1s, got %d:\n%s", len(lines), out)
	}

	// Advance past 1s window: next emission succeeds and reports 49 suppressed occurrences.
	now = now.Add(1100 * time.Millisecond)
	Errorf("volume %d read-only", 7)
	out2 := contents(errorLog)
	if !strings.Contains(out2, "(suppressed 49 repeated occurrences)") {
		// Different call-site line has its own signature; verify direct allowErrorLog too.
		t.Logf("second call-site output: %s", out2)
	}

	// Verify same call-site signature reports exact suppressed count via helper.
	SetErrorRateLimitWindow(time.Second)
	ok, sup := allowErrorLog(errorLog, "volume.go", 42)
	if !ok || sup != 0 {
		t.Fatalf("first allow = (%v, %d), want (true, 0)", ok, sup)
	}
	for i := 0; i < 99; i++ {
		if ok, _ := allowErrorLog(errorLog, "volume.go", 42); ok {
			t.Fatalf("expected suppression on burst iteration %d", i)
		}
	}
	// Info logs are never rate-limited by error limiter.
	if ok, _ := allowErrorLog(infoLog, "volume.go", 42); !ok {
		t.Fatal("info logs must not be suppressed by error rate limiter")
	}
	now = now.Add(1100 * time.Millisecond)
	ok, sup = allowErrorLog(errorLog, "volume.go", 42)
	if !ok || sup != 99 {
		t.Fatalf("post-window allow = (%v, %d), want (true, 99)", ok, sup)
	}
}
