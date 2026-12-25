package operation

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"
	"testing/synctest"
	"time"
)

// The three pairs of three servers holding two copies of a volume.
func pairAssign(n *int) func(context.Context) (*AssignResult, error) {
	pairs := []struct{ vid, primary string }{{"1", "a"}, {"2", "c"}, {"3", "a"}, {"4", "c"}, {"5", "b"}}
	return func(context.Context) (*AssignResult, error) {
		p := pairs[*n%len(pairs)]
		*n++
		return &AssignResult{Fid: p.vid + ",01", Url: p.primary}, nil
	}
}

func TestUploadMovesOnUntilAVolumeTakesIt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var assigns int
		var sent []string
		// server c is away: volumes 1 and 3 have their replica on it, 2 and 4 their primary
		assigned, result, err := UploadToVolume(context.Background(), 1024, pairAssign(&assigns),
			func(ctx context.Context, a *AssignResult) (*UploadResult, error) {
				sent = append(sent, a.Fid)
				switch {
				case a.Url == "c":
					<-ctx.Done()
					return nil, ctx.Err()
				case a.Url == "a":
					return nil, fmt.Errorf("replica breaker open: volume %s replica c temporarily unavailable", a.Fid)
				}
				return &UploadResult{Size: 1024}, nil
			})
		if err != nil || result == nil || assigned.Url != "b" {
			t.Fatalf("assigned %v, err %v", assigned, err)
		}
		// the silent server is waited for once: volume 4 is not sent to it
		if got := fmt.Sprint(sent); got != "[1,01 2,01 3,01 5,01]" {
			t.Fatalf("sent to %s", got)
		}
	})
}

func TestUploadWaitsOnASilentPrimaryOnlyForItsAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var assigns int
		start := time.Now()
		_, _, err := UploadToVolume(context.Background(), 8<<20,
			func(context.Context) (*AssignResult, error) {
				assigns++
				return &AssignResult{Fid: fmt.Sprintf("%d,01", assigns), Url: []string{"silent", "there"}[min(assigns-1, 1)]}, nil
			},
			func(ctx context.Context, a *AssignResult) (*UploadResult, error) {
				if a.Url == "silent" {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return &UploadResult{}, nil
			})
		if err != nil {
			t.Fatal(err)
		}
		if waited, want := time.Since(start), attemptTimeout(8<<20)+50*time.Millisecond; waited != want || waited > 25*time.Second {
			t.Fatalf("waited %v, want %v", waited, want)
		}
	})
}

func TestUploadGivesUpWithinItsBounds(t *testing.T) {
	refused := &url.Error{Op: "Post", URL: "http://x", Err: errors.New("connection refused")}
	for _, c := range []struct {
		name    string
		answer  error
		assigns int
		within  time.Duration
	}{
		{"nobody answers", nil, 3, uploadRetryWindow + attemptTimeout(1)},
		{"every volume unavailable", errors.New("failed to write to replicas for volume 1: x"), maxUploadTries, 12 * time.Second},
		{"every disk full", errors.New("write: no space left on device"), maxDegradedVolumeRetries, time.Second},
		{"open breaker on full disks", errors.New("replica breaker open: volume 1 replica x: volume 1 is read only"), maxDegradedVolumeRetries, time.Second},
		{"a bad request", errors.New("wrong jwt"), 1, time.Second},
		{"refused connections", refused, maxUploadTries, 12 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var assigns int
				start := time.Now()
				_, _, err := UploadToVolume(context.Background(), 1,
					func(context.Context) (*AssignResult, error) {
						assigns++
						return &AssignResult{Fid: fmt.Sprintf("%d,01", assigns), Url: fmt.Sprint(assigns)}, nil
					},
					func(ctx context.Context, a *AssignResult) (*UploadResult, error) {
						if c.answer == nil {
							<-ctx.Done()
							return nil, ctx.Err()
						}
						return nil, c.answer
					})
				if err == nil {
					t.Fatal("want an error")
				}
				if assigns != c.assigns {
					t.Errorf("assigns = %d, want %d", assigns, c.assigns)
				}
				if took := time.Since(start); took > c.within {
					t.Errorf("took %v, want at most %v", took, c.within)
				}
			})
		})
	}
}
