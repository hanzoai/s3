package volume

import (
	"context"
	"errors"
	"io"

	volume_server_pb "hanzo.ai/s3/s3/pb/volume_server_pb"
	vsw "hanzo.ai/s3/s3/wire/volume_server"
)

// A VacuumVolumeCompact stream has no frame for an error and ends the same way
// whether the compaction finished or not, so the server says which in values of
// processed_bytes that no progress can take. It opens with compactStarted and
// ends with one of the others. A peer that does neither sends and expects only
// progress.
const (
	compactStarted int64 = 0
	compactDone    int64 = -1
	compactRefused int64 = -2
	compactFailed  int64 = -3
)

// compactServe runs one compaction for the client on s. The client may ask it to
// stop, which cancels the context the engine sees.
func compactServe(vs volume_server_pb.VolumeServerServer, req *volume_server_pb.VacuumVolumeCompactRequest, s vsw.VacuumVolumeCompactServerStream) error {
	ctx, cancel := context.WithCancel(context.WithoutCancel(s.Context()))
	defer cancel()
	go func() {
		if s.AwaitCancel() {
			cancel()
		}
	}()

	out := &vacuumVolumeCompactSend{out: s, ctx: ctx}
	say := func(code int64) error {
		return out.Send(&volume_server_pb.VacuumVolumeCompactResponse{ProcessedBytes: code})
	}
	if err := say(compactStarted); err != nil {
		return err
	}
	err := vs.VacuumVolumeCompact(req, out)
	switch {
	case err == nil:
		return say(compactDone)
	case errors.Is(err, volume_server_pb.ErrCompacting):
		_ = say(compactRefused)
	default:
		_ = say(compactFailed)
	}
	return err
}

// vacuumVolumeCompactClientStream reports progress until io.EOF, which means the
// compaction finished, or the error it ended with. Once ctx is cancelled, Recv
// asks the server to stop and returns at once.
type vacuumVolumeCompactClientStream struct {
	ctx           context.Context
	s             *vsw.VacuumVolumeCompactClientStream
	started, done bool
}

func newCompactClientStream(ctx context.Context, s *vsw.VacuumVolumeCompactClientStream) *vacuumVolumeCompactClientStream {
	return &vacuumVolumeCompactClientStream{ctx: ctx, s: s}
}

func (x *vacuumVolumeCompactClientStream) Recv() (*volume_server_pb.VacuumVolumeCompactResponse, error) {
	resp, err := x.recv()
	if err != nil {
		x.s.Done()
	}
	return resp, err
}

func (x *vacuumVolumeCompactClientStream) recv() (*volume_server_pb.VacuumVolumeCompactResponse, error) {
	type frame struct {
		v   vsw.VacuumVolumeCompactResponse
		err error
	}
	for {
		received := make(chan frame, 1)
		go func() {
			v, err := x.s.Recv()
			received <- frame{v, err}
		}()
		var f frame
		select {
		case f = <-received:
		case <-x.ctx.Done():
			x.s.Cancel()
			// the reader ends with the stream or its connection
			return nil, context.Cause(x.ctx)
		}
		if f.err == io.EOF && x.started && !x.done {
			return nil, volume_server_pb.ErrCompactionFailed
		}
		if f.err != nil {
			return nil, f.err
		}
		resp := VacuumVolumeCompactRespFromView(f.v)
		switch resp.ProcessedBytes {
		case compactStarted:
			x.started = true
		case compactDone:
			x.done = true
			continue
		case compactRefused:
			return nil, volume_server_pb.ErrCompacting
		case compactFailed:
			return nil, volume_server_pb.ErrCompactionFailed
		}
		return resp, nil
	}
}
