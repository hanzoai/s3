package stats

import (
	"github.com/hanzoai/s3/s3/metrics"
)

var (
	S3LifecycleBlockerCountGauge = metrics.NewGauge(
		"s3_lifecycle_blocker_count",
		"Number of currently active blockers for S3 lifecycle operations.",
	)

	S3LifecycleRetryCounter = metrics.NewCounter(
		"s3_lifecycle_retry_total",
		"Total number of retries performed by S3 lifecycle operations.",
	)

	S3LifecycleBootstrapProgressGauge = metrics.NewGauge(
		"s3_lifecycle_bootstrap_progress",
		"Progress of the S3 lifecycle bootstrap process (0-1).",
	)

	S3LifecycleBootstrapDispatchCounter = metrics.NewCounterVec(
		"s3_lifecycle_bootstrap_dispatch_total",
		"Total number of dispatch operations during bootstrap.",
		[]string{"bucket", "kind"},
	)
)
