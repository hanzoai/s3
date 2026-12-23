//go:build !linux

package pb

import (
	"syscall"
	"time"
)

// limitUnacked needs Linux's TCP_USER_TIMEOUT; elsewhere the system's own limit applies.
func limitUnacked(syscall.RawConn, time.Duration) error { return nil }
