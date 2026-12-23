package pb

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// limitUnacked makes the kernel close the connection once sent data has gone
// unacknowledged for d. Keepalive alone does not: it stays silent while data is
// waiting for an answer.
func limitUnacked(rc syscall.RawConn, d time.Duration) error {
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_USER_TIMEOUT, int(d.Milliseconds()))
	}); err != nil {
		return err
	}
	return serr
}
