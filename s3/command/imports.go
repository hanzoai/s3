package command

import (
	_ "net/http/pprof"

	_ "hanzo.ai/s3/s3/remote_storage/s3"

	_ "hanzo.ai/s3/s3/replication/sink/filersink"
	_ "hanzo.ai/s3/s3/replication/sink/localsink"
	_ "hanzo.ai/s3/s3/replication/sink/s3sink"

	_ "hanzo.ai/s3/s3/filer/sqlite"

	_ "hanzo.ai/s3/s3/credential/filer_etc"
)
