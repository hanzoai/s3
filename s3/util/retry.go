package util

import (
	"context"
	"math/rand/v2"
	"strings"
	"time"

	"hanzo.ai/s3/s3/glog"
)

// JitteredDelay applies ±25% jitter to d with a 50ms floor to avoid
// synchronized thundering-herd retries across clients.
func JitteredDelay(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	delta := float64(d) * 0.25
	j := time.Duration(float64(d) + (rand.Float64()*2-1)*delta)
	if j < 50*time.Millisecond {
		return 50 * time.Millisecond
	}
	return j
}

func jitteredDelay(d time.Duration) time.Duration {
	return JitteredDelay(d)
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	select {
	case <-ctx.Done():
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var RetryWaitTime = 6 * time.Second

func Retry(name string, job func() error) (err error) {
	return RetryCtx(context.Background(), name, job)
}

// RetryCtx retries job on transient "transport" errors with jittered backoff
// while respecting context cancellation and avoiding a trailing sleep after
// the final attempt.
func RetryCtx(ctx context.Context, name string, job func() error) (err error) {
	waitTime := time.Second
	hasErr := false
	for waitTime < RetryWaitTime {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = job()
		if err == nil {
			if hasErr {
				glog.V(0).Infof("retry %s successfully", name)
			}
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if strings.Contains(err.Error(), "transport") {
			hasErr = true
			glog.V(0).Infof("retry %s: err: %v", name, err)
		} else {
			break
		}
		nextWait := waitTime + waitTime/2
		if nextWait >= RetryWaitTime {
			break
		}
		if sleepErr := sleepWithContext(ctx, jitteredDelay(waitTime)); sleepErr != nil {
			return sleepErr
		}
		waitTime = nextWait
	}
	return err
}

func MultiRetry(name string, errList []string, job func() error) (err error) {
	return MultiRetryCtx(context.Background(), name, errList, job)
}

// MultiRetryCtx retries job when err matches any pattern in errList using
// jittered backoff, respecting ctx cancellation and skipping trailing sleep
// after the last attempt.
func MultiRetryCtx(ctx context.Context, name string, errList []string, job func() error) (err error) {
	return MultiRetryIfCtx(ctx, name, func(e error) bool {
		return containErr(e.Error(), errList)
	}, job)
}

// MultiRetryIfCtx retries job while shouldRetry(err) is true, using jittered
// backoff, respecting ctx cancellation, and skipping trailing sleep after the
// final attempt.
func MultiRetryIfCtx(ctx context.Context, name string, shouldRetry func(error) bool, job func() error) (err error) {
	waitTime := time.Second
	hasErr := false
	for waitTime < RetryWaitTime {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err = job()
		if err == nil {
			if hasErr {
				glog.V(0).Infof("retry %s successfully", name)
			}
			break
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if shouldRetry != nil && shouldRetry(err) {
			hasErr = true
			glog.V(0).Infof("retry %s: err: %v", name, err)
		} else {
			break
		}
		nextWait := waitTime + waitTime/2
		if nextWait >= RetryWaitTime {
			break
		}
		if sleepErr := sleepWithContext(ctx, jitteredDelay(waitTime)); sleepErr != nil {
			return sleepErr
		}
		waitTime = nextWait
	}
	return err
}

// RetryUntil retries until the job returns no error or onErrFn returns false
func RetryUntil(name string, job func() error, onErrFn func(err error) (shouldContinue bool)) error {
	return RetryUntilCtx(context.Background(), name, job, onErrFn)
}

// RetryUntilCtx retries until job returns nil, onErrFn returns false, or ctx is done.
func RetryUntilCtx(ctx context.Context, name string, job func() error, onErrFn func(err error) (shouldContinue bool)) error {
	waitTime := time.Second
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := job()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if onErrFn(err) {
			if strings.Contains(err.Error(), "transport") || strings.Contains(err.Error(), "ResourceExhausted") || strings.Contains(err.Error(), "Unavailable") {
				glog.V(0).Infof("retry %s: err: %v", name, err)
			}
			if sleepErr := sleepWithContext(ctx, jitteredDelay(waitTime)); sleepErr != nil {
				return sleepErr
			}
			if waitTime < RetryWaitTime {
				waitTime += waitTime / 2
			}
			continue
		} else {
			return err
		}
	}
}

// RetryWithBackoff retries an operation on transient errors with jittered
// exponential backoff, respecting context cancellation and a maximum retry duration.
// Returns nil on success, ctx.Err() on context cancellation, or the last error
// when maxDuration is exceeded or a non-retriable error occurs.
func RetryWithBackoff(ctx context.Context, name string, maxDuration time.Duration, shouldRetry func(error) bool, operation func() error) error {
	waitTime := time.Second
	maxWaitTime := RetryWaitTime
	deadline := time.Now().Add(maxDuration)
	var lastErr error
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Until(deadline) <= 0 {
			if lastErr != nil {
				glog.V(0).Infof("retry %s: giving up after %v: %v", name, maxDuration, lastErr)
				return lastErr
			}
		}
		err := operation()
		if err == nil {
			return nil
		}
		lastErr = err
		if !shouldRetry(err) {
			return err
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			glog.V(0).Infof("retry %s: giving up after %v: %v", name, maxDuration, err)
			return err
		}
		sleepTime := jitteredDelay(waitTime)
		if sleepTime > maxWaitTime {
			sleepTime = maxWaitTime
		}
		if sleepTime > remaining {
			sleepTime = remaining
		}
		glog.V(1).Infof("retry %s: retrying in %v: %v", name, sleepTime, err)
		if sleepErr := sleepWithContext(ctx, sleepTime); sleepErr != nil {
			return sleepErr
		}
		waitTime += waitTime / 2
		if waitTime > maxWaitTime {
			waitTime = maxWaitTime
		}
	}
}

// Nvl return the first non-empty string
func Nvl(values ...string) string {
	for _, s := range values {
		if s != "" {
			return s
		}
	}
	return ""
}

func containErr(err string, errList []string) bool {
	for _, e := range errList {
		if strings.Contains(err, e) {
			return true
		}
	}
	return false
}
