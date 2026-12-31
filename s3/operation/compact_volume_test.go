package operation

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"hanzo.ai/s3/s3/pb/rpc"
	"hanzo.ai/s3/s3/pb/volume_server_pb"
)

// compactingServer reports each of its frames after the delay before it, then
// ends the stream.
type compactingServer struct {
	volume_server_pb.VolumeServerClient
	ctx    context.Context
	frames []frameAfter
}

type frameAfter struct {
	delay  time.Duration
	copied int64
}

func (s *compactingServer) VacuumVolumeCompact(ctx context.Context, _ *volume_server_pb.VacuumVolumeCompactRequest) (rpc.ServerStream[volume_server_pb.VacuumVolumeCompactResponse], error) {
	s.ctx = ctx
	return s, nil
}

func (s *compactingServer) Recv() (*volume_server_pb.VacuumVolumeCompactResponse, error) {
	if len(s.frames) == 0 {
		return nil, io.EOF
	}
	f := s.frames[0]
	s.frames = s.frames[1:]
	select {
	case <-time.After(f.delay):
		return &volume_server_pb.VacuumVolumeCompactResponse{ProcessedBytes: f.copied}, nil
	case <-s.ctx.Done():
		return nil, context.Cause(s.ctx)
	}
}

func TestCompactVolumeWaitsWhileThereIsProgress(t *testing.T) {
	const total = 93 * time.Minute
	every := func(delay time.Duration, n int, first ...frameAfter) []frameAfter {
		for i := range n {
			first = append(first, frameAfter{delay, int64(i+1) << 27})
		}
		return first
	}
	start := frameAfter{}
	for name, c := range map[string]struct {
		frames []frameAfter
		ended  time.Duration
		err    error
	}{
		"a server that reports may take as long as it takes": {every(9*time.Minute, 30, start), 270 * time.Minute, nil},
		"and is given up ten minutes after its last report":  {append(every(time.Minute, 3, start), frameAfter{time.Hour, 1 << 40}), 13 * time.Minute, errCompactStalled},
		// servers that predate the reports: their first is well into the volume,
		// and nothing says when the next will come
		"an older server has the total time": {[]frameAfter{{time.Minute, 1 << 27}, {80 * time.Minute, 1 << 34}}, 81 * time.Minute, nil},
		"and is given up when it has had it": {[]frameAfter{{time.Minute, 1 << 27}, {200 * time.Minute, 1 << 34}}, total, errCompactStalled},
		"an older server that says nothing":  {nil, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				err := CompactVolume(context.Background(), &compactingServer{frames: c.frames},
					&volume_server_pb.VacuumVolumeCompactRequest{VolumeId: 1}, total,
					func(*volume_server_pb.VacuumVolumeCompactResponse) {})
				if !errors.Is(err, c.err) {
					t.Fatalf("err = %v, want %v", err, c.err)
				}
				if took := time.Since(began); took != c.ended {
					t.Fatalf("ended after %v, want %v", took, c.ended)
				}
			})
		})
	}
}

func TestCompactVolumeBoundedIdleAndMaxDuration(t *testing.T) {
	const (
		idle = 5 * time.Minute
		maxD = 15 * time.Minute
	)
	for name, c := range map[string]struct {
		frames []frameAfter
		ended  time.Duration
		err    error
	}{
		"stalled before first frame gives up at idle timeout": {
			frames: []frameAfter{{time.Hour, 0}},
			ended:  idle,
			err:    errCompactStalled,
		},
		"stalled mid-stream gives up at idle timeout": {
			frames: []frameAfter{{2 * time.Minute, 1 << 27}, {time.Hour, 2 << 27}},
			ended:  2*time.Minute + idle,
			err:    errCompactStalled,
		},
		"active progress completes before max duration": {
			frames: []frameAfter{{4 * time.Minute, 1 << 27}, {4 * time.Minute, 2 << 27}, {4 * time.Minute, 3 << 27}},
			ended:  12 * time.Minute,
			err:    nil,
		},
		"continuous slow progress caps at max duration": {
			frames: []frameAfter{{4 * time.Minute, 1 << 27}, {4 * time.Minute, 2 << 27}, {4 * time.Minute, 3 << 27}, {4 * time.Minute, 4 << 27}},
			ended:  maxD,
			err:    errCompactStalled,
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				began := time.Now()
				err := CompactVolumeBounded(context.Background(), &compactingServer{frames: c.frames},
					&volume_server_pb.VacuumVolumeCompactRequest{VolumeId: 1}, idle, maxD,
					func(*volume_server_pb.VacuumVolumeCompactResponse) {})
				if !errors.Is(err, c.err) {
					t.Fatalf("err = %v, want %v", err, c.err)
				}
				if took := time.Since(began); took != c.ended {
					t.Fatalf("ended after %v, want %v", took, c.ended)
				}
			})
		})
	}
}
