package pb

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"zap-proto.io/go/transport"
)

const ownNetwork = "S3_TEST_OWN_NETWORK"

// setLoopback turns the loopback interface of this network namespace on or off.
func setLoopback(t *testing.T, up bool) {
	t.Helper()
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	req, err := unix.NewIfreq("lo")
	if err != nil {
		t.Fatal(err)
	}
	if up {
		req.SetUint16(unix.IFF_UP)
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, req); errors.Is(err, unix.EPERM) {
		t.Skip("this kernel gives a user's own namespace no control of its network")
	} else if err != nil {
		t.Fatal(err)
	}
}

// A peer that vanishes without a word, as a rebooted machine does, must end the
// connection within the limit even while the caller keeps sending. The
// transport's own dialer is the control: its connection still looks alive.
func TestDialPurePQNoticesAVanishedPeer(t *testing.T) {
	if os.Getenv(ownNetwork) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), ownNetwork+"=1")
		cmd.SysProcAttr = &syscall.SysProcAttr{
			Cloneflags:  syscall.CLONE_NEWUSER | syscall.CLONE_NEWNET,
			UidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getuid(), Size: 1}},
			GidMappings: []syscall.SysProcIDMap{{ContainerID: 0, HostID: os.Getgid(), Size: 1}},
		}
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if err != nil && !errors.As(err, &exit) {
			t.Skipf("no network namespace of our own here: %v", err)
		}
		t.Logf("%s", out)
		if err != nil {
			t.Fatal(err)
		}
		return
	}

	setLoopback(t, true)
	addr, cfg := zapTestServer(t)
	const limit = 2 * time.Second
	limited, err := dialPurePQ(addr, cfg, limit)
	if err != nil {
		t.Fatal(err)
	}
	defer limited.Close()
	control, err := transport.DialPurePQ("tcp", addr, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()

	ended := make(chan time.Time, 1)
	stop := make(chan struct{})
	defer close(stop)
	for _, c := range []transport.Conn{limited, control} {
		s, err := c.OpenStream(1, nil)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			for {
				select {
				case <-stop:
					return
				case <-time.After(100 * time.Millisecond):
					_ = s.Send([]byte("heartbeat"))
				}
			}
		}()
		if c == limited {
			go func() {
				if _, err := s.Recv(); err != nil && !errors.Is(err, io.EOF) {
					ended <- time.Now()
				}
			}()
		}
	}
	time.Sleep(limit + time.Second)
	if limited.IsClosed() || control.IsClosed() {
		t.Fatal("a connection to a live peer was closed")
	}

	setLoopback(t, false)
	gone := time.Now()
	select {
	case at := <-ended:
		t.Logf("noticed after %v", at.Sub(gone).Round(time.Millisecond))
	case <-time.After(4 * limit):
		t.Fatalf("a vanished peer was not noticed in %v", 4*limit)
	}
	if !limited.IsClosed() {
		t.Error("the stream ended but its connection is still offered for reuse")
	}
	if control.IsClosed() {
		t.Error("the control closed too, so this test proves nothing")
	}
}
