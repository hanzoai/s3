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
