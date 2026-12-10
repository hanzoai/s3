package util

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRetryUntil(t *testing.T) {
	// Test case 1: Function succeeds immediately
	t.Run("SucceedsImmediately", func(t *testing.T) {
		callCount := 0
		err := RetryUntil("test", func() error {
			callCount++
			return nil
		}, func(err error) bool {
			return false
		})

		if err != nil {
			t.Errorf("Expected no error, got %v", err)
		}
		if callCount != 1 {
			t.Errorf("Expected 1 call, got %d", callCount)
		}
	})

	// Test case 2: Function fails with retryable error, then succeeds
	t.Run("SucceedsAfterRetry", func(t *testing.T) {
		callCount := 0
		err := RetryUntil("test", func() error {
			callCount++
			if callCount < 3 {
				return errors.New("retryable error")
			}
			return nil
		}, func(err error) bool {
			return err.Error() == "retryable error"
		})

		if err != nil {
			t.Errorf("Expected no error, got %v", err)
		}
		if callCount != 3 {
			t.Errorf("Expected 3 calls, got %d", callCount)
		}
	})

	// Test case 3: Function fails with non-retryable error
	t.Run("FailsNonRetryable", func(t *testing.T) {
		callCount := 0
		err := RetryUntil("test", func() error {
			callCount++
			return errors.New("fatal error")
		}, func(err error) bool {
			return err.Error() == "retryable error"
		})

		if err == nil || err.Error() != "fatal error" {
			t.Errorf("Expected 'fatal error', got %v", err)
		}
		if callCount != 1 {
			t.Errorf("Expected 1 call, got %d", callCount)
		}
	})
}

func TestRetryWithBackoff(t *testing.T) {
	retryableErr := errors.New("unavailable")
	shouldRetry := func(err error) bool { return err == retryableErr }

	t.Run("SucceedsAfterRetries", func(t *testing.T) {
		callCount := 0
		err := RetryWithBackoff(context.Background(), "test", 30*time.Second, shouldRetry, func() error {
			callCount++
			if callCount < 3 {
				return retryableErr
			}
			return nil
		})
		if err != nil {
			t.Errorf("expected success, got %v", err)
		}
		if callCount != 3 {
			t.Errorf("expected 3 calls, got %d", callCount)
		}
	})

	t.Run("StopsOnNonRetryableError", func(t *testing.T) {
		callCount := 0
		fatalErr := errors.New("fatal")
		err := RetryWithBackoff(context.Background(), "test", 30*time.Second, shouldRetry, func() error {
			callCount++
			return fatalErr
		})
		if err != fatalErr {
			t.Errorf("expected fatal error, got %v", err)
		}
		if callCount != 1 {
			t.Errorf("expected 1 call, got %d", callCount)
		}
	})

	t.Run("StopsOnContextCancel", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		callCount := 0
		start := time.Now()
		err := RetryWithBackoff(ctx, "test", 30*time.Second, shouldRetry, func() error {
			callCount++
			return retryableErr
		})
		elapsed := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("expected DeadlineExceeded, got %v", err)
		}
		if callCount <= 1 {
			t.Errorf("expected multiple calls, got %d", callCount)
		}
		if elapsed > 5*time.Second {
			t.Errorf("took %v, expected to stop near 2s deadline", elapsed)
		}
	})

	t.Run("StopsOnMaxDuration", func(t *testing.T) {
		callCount := 0
		start := time.Now()
		err := RetryWithBackoff(context.Background(), "test", 3*time.Second, shouldRetry, func() error {
			callCount++
			return retryableErr
		})
		elapsed := time.Since(start)
		if err != retryableErr {
			t.Errorf("expected retryable error, got %v", err)
		}
		if callCount <= 1 {
			t.Errorf("expected multiple calls, got %d", callCount)
		}
		// Should stop around 3s (maxDuration), not run forever
		if elapsed > 6*time.Second {
			t.Errorf("took %v, expected to stop near 3s maxDuration", elapsed)
		}
	})
}

func TestJitteredDelayBounds(t *testing.T) {
	if got := JitteredDelay(0); got != 0 {
		t.Fatalf("JitteredDelay(0) = %v, want 0", got)
	}
	base := time.Second
	for i := 0; i < 100; i++ {
		got := JitteredDelay(base)
		if got < 750*time.Millisecond || got > 1250*time.Millisecond {
			t.Fatalf("JitteredDelay(%v) = %v out of ±25%% bounds", base, got)
		}
	}
	// Floor check for tiny positive durations.
	if got := JitteredDelay(10 * time.Millisecond); got < 50*time.Millisecond {
		t.Fatalf("JitteredDelay(10ms) = %v below 50ms floor", got)
	}
}

func TestRetryCtxAndMultiRetryCtxCancelFast(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	calls := 0
	err := RetryCtx(ctx, "cancel-test", func() error {
		calls++
		return errors.New("transport unavailable")
	})
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 attempt before ctx cancel during backoff, got %d", calls)
	}
	if elapsed > time.Second {
		t.Fatalf("RetryCtx did not abort promptly on ctx cancel: took %v", elapsed)
	}

	// Verify MultiRetryCtx skips useless trailing sleep after final attempt.
	origWait := RetryWaitTime
	RetryWaitTime = 1600 * time.Millisecond // allows attempt 1 (wait 1s -> next 1.5s < 1.6s) and attempt 2 (next 2.25s >= 1.6s -> no sleep!)
	defer func() { RetryWaitTime = origWait }()

	start = time.Now()
	multiCalls := 0
	err = MultiRetryCtx(context.Background(), "no-trailing-sleep", []string{"transport"}, func() error {
		multiCalls++
		return errors.New("transport reset")
	})
	elapsed = time.Since(start)
	if err == nil {
		t.Fatal("expected error from MultiRetryCtx")
	}
	if multiCalls != 2 {
		t.Fatalf("expected 2 attempts, got %d", multiCalls)
	}
	// Only 1 sleep (~0.75s..1.25s) between attempt 1 and 2; NO ~1.5s trailing sleep after attempt 2.
	if elapsed > 1800*time.Millisecond {
		t.Fatalf("MultiRetryCtx wasted time on trailing sleep after final failure: elapsed=%v", elapsed)
	}
}
