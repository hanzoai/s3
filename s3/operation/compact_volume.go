package operation

import (
	"context"
	"errors"
	"io"
	"time"

	"hanzo.ai/s3/s3/pb/volume_server_pb"
)

// compactIdle is how long a compaction may go without a report of progress. A
// volume server reports every 128 MiB it copies, and at least every minute
// while it copies anything.
const compactIdle = 10 * time.Minute

var errCompactStalled = errors.New("compaction made no progress for too long")

// CompactVolume has a volume server compact one volume and waits while it gets
// on, calling progress with each report. A server that opens with processed
// bytes of 0 says how it gets on, and is given up after ten minutes without a
// report. One that does not is given up after total. Giving up, like cancelling
// ctx, asks the server to stop.
func CompactVolume(ctx context.Context, client volume_server_pb.VolumeServerClient,
	request *volume_server_pb.VacuumVolumeCompactRequest, total time.Duration,
	progress func(*volume_server_pb.VacuumVolumeCompactResponse),
) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	wait := time.AfterFunc(total, func() { cancel(errCompactStalled) })
	defer wait.Stop()

	stream, err := client.VacuumVolumeCompact(ctx, request)
	if err != nil {
		return err
	}
	reports := false
	for first := true; ; first = false {
		response, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		reports = reports || first && response.ProcessedBytes == 0
		if reports {
			wait.Reset(compactIdle)
		}
		progress(response)
	}
}

// CompactVolumeBounded runs VacuumVolumeCompact with BOTH a bounded per-progress
// idle timeout (armed immediately before the first frame so a stalled ZAP stream
// never wedges the master vacuum lock) AND a hard per-volume maximum duration.
func CompactVolumeBounded(ctx context.Context, client volume_server_pb.VolumeServerClient,
	request *volume_server_pb.VacuumVolumeCompactRequest,
	idleTimeout, maxDuration time.Duration,
	progress func(*volume_server_pb.VacuumVolumeCompactResponse),
) error {
	if maxDuration > 0 {
		var maxCancel context.CancelFunc
		ctx, maxCancel = context.WithTimeoutCause(ctx, maxDuration, errCompactStalled)
		defer maxCancel()
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	var idleTimer *time.Timer
	if idleTimeout > 0 {
		idleTimer = time.AfterFunc(idleTimeout, func() { cancel(errCompactStalled) })
		defer idleTimer.Stop()
	}

	stream, err := client.VacuumVolumeCompact(ctx, request)
	if err != nil {
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		return err
	}
	for {
		response, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return context.Cause(ctx)
			}
			return err
		}
		if idleTimer != nil {
			idleTimer.Reset(idleTimeout)
		}
		if progress != nil {
			progress(response)
		}
	}
}
