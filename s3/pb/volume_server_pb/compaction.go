package volume_server_pb

import "errors"

var (
	// ErrCompacting is a volume server's answer while it is compacting: it runs
	// one compaction at a time.
	ErrCompacting = errors.New("volume server is compacting")
	// ErrCompactionFailed is a compaction that did not finish. The volume
	// server's log says why.
	ErrCompactionFailed = errors.New("compaction failed on the volume server")
)
