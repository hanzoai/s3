# Hanzo S3

## Overview
Go module: `github.com/hanzoai/s3`

hanzoai/s3 is Hanzo's native S3-compatible object store, Apache-2.0. Third-party
copyright notices the source carries are listed in `NOTICE`.

### Retained copyright notices

Seven files carry Apache-2.0 per-file copyright headers from their original authors:
`s3/s3api/s3err/s3-error.go`, `s3/s3api/s3_constants/header.go`,
`s3/s3api/policy/postpolicyform.go`, `s3/s3api/policy/post-policy_test.go`,
`s3/s3api/chunked_reader_v4.go`, `s3/s3api/auth_signature_v{2,4}.go`. Apache-2.0 §4(c)
requires keeping those header lines exactly as written; `NOTICE` lists them. Apart from
those lines and `LICENSE`/`NOTICE`, no other product's name appears in this repo —
`TestNoForeignProductNames` (`s3/command/names_test.go`) fails if one does. Grep
case-sensitively: a case-insensitive search also matches the `mini` command's options struct.

The CRC64-NVME checksum (`x-amz-checksum-crc64nvme`, AWS S3 additional checksums) comes
from `github.com/hanzos3/crc64nvme`, imported by `s3/s3api/chunked_reader_v4.go`.

The binary is **`s3`**. All internal code imports `github.com/hanzoai/s3`. Its two utility libs are Hanzo modules too: `github.com/hanzoai/goexif` (v1.0.4) and `github.com/hanzoai/go-fuse/v2` (v2.9.4) Each fork retains its upstream license verbatim: `goexif` under **BSD-2-Clause** (Robert Carlsen), `go-fuse` under **BSD-3-Clause** (the Go-FUSE Authors / hanwen + AUTHORS) — neither has a `NOTICE`. (The s3 codebase itself is Apache-2.0 with its own `NOTICE` — separate from these two BSD libs.)

## Build & Run
```bash
CGO_ENABLED=0 go build -trimpath -o s3 ./s3
./s3 server -s3 -s3.port=9000 -dir=/data    # all-in-one: master + volume + filer + s3
```

## Image
`ghcr.io/hanzoai/s3` — built from the root `Dockerfile` by `.hanzo/workflows/release.yml` on the
git.hanzo.ai runner (`hanzo-build-linux-amd64`). There is no `.github/workflows` here: the GitHub
runner fleet is offline, so the forge is the only builder. `ENTRYPOINT ["s3"]`; default `CMD` runs
the all-in-one server with the S3 gateway on `:9000`.

### Go builder stages — pin ≥ go.mod, and always `GOTOOLCHAIN=auto`
The official `golang` images ship `ENV GOTOOLCHAIN=local`. A builder stage older than the governing
`go.mod` directive therefore dies instead of upgrading:
`go: go.mod requires go >= 1.26.5 (running go 1.26.4; GOTOOLCHAIN=local)`.
Every Go builder stage in this repo pins an exact `golang:<version>-<variant>` **and** sets
`ENV GOTOOLCHAIN=auto`, so a later bump to the directive downloads a checksum-verified toolchain
(sum.golang.org) rather than hard-failing. Two independent halves — keep both.

This is a **multi-module** repo, so "the governing `go.mod`" is decided by the image's *build
context*, not by where the Dockerfile sits. `test/kafka/Dockerfile.s3` and
`test/kafka/Dockerfile.kafka-gateway` live under `test/` but build with `context: ../..` and so are
governed by the **root** `go.mod`. The rule is transitive as well: `test/kafka` declares `go 1.25.0`
yet `replace github.com/hanzoai/s3 => ../../`, and a *dependency* whose directive outranks the
toolchain fails identically (`module ../../ requires go >= 1.26.5`). Read the compose/Makefile
context before choosing a base.

`docker/Dockerfile.foundationdb_large` is deliberately left on its old base: nothing builds it —
no `docker/Makefile` target, no compose service, no workflow. Its only mention repo-wide is a
help string echoed by `docker/get_fdb_checksum.sh`.

## S-Chain — engines on top

Hanzo S3 is the platform's distributed object-storage substrate, **"S-Chain"**. Query
and compute engines build on it, both storing their data here as objects:

- **Datastore** — the OLAP (columnar) engine, a ClickHouse fork
  ([hanzoai/datastore](https://github.com/hanzoai/datastore)). Its `MergeTree` parts
  live here, so stateless compute replicas share one zero-copy copy of the data
  (proven PoC: 5M-row table on S3, two compute nodes, one physical copy).
- **Decentralized SQL** — the planned OLTP engine (SQLite/Base), designed not yet
  built: one encrypted database file per user/project, also stored here.

Direction (not yet shipped): Quasar (post-quantum, leaderless) consensus for the small
commitments, with bulk data staying in S-Chain object storage. Hanzo S3's own transport
is already ZAP-native (see the gRPC-rip section below). See the Datastore design paper,
`hanzo-datastore/` in [hanzoai/papers](https://github.com/hanzoai/papers).

## Filer metadata store: zapdb (leveldb ripped)
The filer's on-disk metadata `FilerStore` is **zapdb** (`github.com/luxfi/zapdb`, a
transactional LSM-tree KV — Badger-derived; its Go package is `package badger`, so
import it aliased: `zapdb "github.com/luxfi/zapdb"`).
- Store: `s3/filer/zapdb/` (`zapdb_store.go` + `zapdb_store_kv.go`). `GetName()` =
  `"zapdb"`; registered in `init()` via `filer.Stores`. Key encoding is byte-for-byte
  identical to the old leveldb store (`dir\x00name`), so the on-disk key layout is the
  same shape.
- The FUSE mount holds a concrete `*zapdb.ZapDBStore` for batch writes:
  `s3/mount/meta_cache/meta_cache.go` (`zapdbStore` field + `openMetaStore` +
  `BatchInsertEntries`).
- Default store when no `filer.toml` is present: `s3/server/filer_server.go` sets
  `zapdb.enabled`/`zapdb.dir` (was `leveldb2`).
- `s3/filer/leveldb/` is **deleted**. goleveldb (`syndtr/goleveldb`) remains a dep ONLY
  for the volume server's needle-map index (`s3/storage/needle_map_leveldb.go`,
  `chunk_cache`) — a different subsystem; do not confuse it with the filer store.
- SQLite store (`-tags sqlite`) owns its own SQL generator now
  (`s3/filer/sqlite/sqlite_sql_gen.go`, `SqlGenSqlite`) — the deleted `filer/mysql`
  backend used to supply `SqlGenMysql`; that dangling import is gone.
- Dead DB drivers from the 20-backend rip were dropped via `go mod tidy`
  (go-sql-driver/mysql, mongo-driver*, gocql, arangodb, go-redis, tarantool, tikv,
  ydb, gohbase, olivere/elastic*). *elastic stays (meta-tail CLI); mongo-driver stays
  as a pure transitive dep.

## Filer peer metadata aggregation
Every filer follows every filer of its group, itself included, through
`SubscribeLocalMetadata` (`s3/filer/meta_aggregator.go`). The master re-announces all
peers whenever a filer's master stream reconnects, and each announcement re-subscribes
under the same client name with a higher epoch.
- `log_buffer.LogBuffer` notification channels belong to one reader: `RegisterSubscriber()`
  returns a private channel and `UnregisterSubscriber(ch)` takes it back. Never key them by
  reader name. A re-subscribed client has two readers with one name for a moment; a shared
  channel is closed when the first leaves, and a closed channel makes
  `awaitNotificationOrTimeout` return at once, so the other reader spins at one core or more
  until its stream ends. Covered by `log_read_spin_test.go`.
- A failed peer attempt waits `peerRetryDelay`: 2 s doubling to 30 s with +-25% jitter,
  restarting after an attempt that stayed connected for 30 s. The wait ends the moment the
  master drops the peer, and a peer the master announces again is followed without waiting.

## gRPC rip — transport status
The filer, master, and **MQ broker** RPC services run **end to end over the native
ZAP transport** (`zap-proto/go`); gRPC is gone from those paths. Error semantics cross the wire as
the error STRING, not a gRPC status: each server tags a failure with its PascalCase
code name (e.g. `fmt.Errorf("Unavailable: ...")`, `fmt.Errorf("NotFound: ...")`) and
the ZAP dispatch ships `herr.Error()` verbatim, so the name survives to the client.
**Classify errors by `strings.Contains(err.Error(), "<CodeName>")`** — the one way,
already used in `s3/util/retry.go`. Do NOT reintroduce `google.golang.org/grpc/{codes,status}`
for filer/master error mapping. The filer's not-found is normalized back to the
`filer_pb.ErrNotFound` sentinel by `filer_pb.LookupEntry`, so `errors.Is(err, ErrNotFound)`
also works there. A round-trip proof lives in `s3/masterzap/error_propagation_test.go`.

The MQ broker rip mirrors filer/master exactly: `pb/mq_pb/mq_broker_grpc.pb.go` is
grpc-free (client iface returns `pb/rpc` stream seams, no `grpc.CallOption`; server
iface is a plain method set; all `Register*`/`ServiceDesc`/`_Handler`/`Unimplemented`-
via-grpc scaffolding deleted, replaced by a de-grpc'd `UnimplementedHanzoMessagingServer`
that returns a plain error). `mqzap/client.go` returns `rpc.{Bidi,Client,Server}Stream`;
`mqzap/stream_server.go` drops the `grpc.ServerStream` embed. `command/mq_broker.go`
serves ZAP (unary `Dispatch` + 7-stream `StreamHandler`); `pb.WithBrokerGrpcClient`
dials ZAP via `brokerPool`. The last gRPC broker dial (`admin/dash/admin_server.go`
`UpdateTopicRetention`) now uses `pb.WithBrokerGrpcClient` too. Broker engine methods
(`mq/broker/broker_grpc_*.go`) keep their `mq_pb.HanzoMessaging_*Server` signatures —
those names are now plain `Send/Recv/Context` interfaces, not grpc generic streams.

gRPC has been ripped from **every** RPC path. **Zero `.go` files in the main module
import `google.golang.org/grpc`** — `grep -rl google.golang.org/grpc s3/` returns 0.
The items previously listed here as "still load-bearing" (volume RPC, raft, cert
hot-reload, core dial/server, request-id) are all now native/ZAP:
- **Volume server RPC** rides ZAP: `pb/volume_server_pb/volume_server_grpc.pb.go` is
  grpc-free (client iface returns `pb/rpc` stream seams; server iface is a plain method
  set). `volumezap/client.go` and `server/raft_hashicorp.go` are gone.
- **Cert hot-reload** (`security/certreload/certreload.go`) is a native file-watching
  provider — no grpc `certprovider`/`pemfile`; the surviving "grpc" mentions there are
  comments naming only what it replaced.
- Error semantics still cross the wire as the PascalCase code-name STRING (see above),
  classified by `strings.Contains` — never reintroduce `google.golang.org/grpc/{codes,status}`.

**`google.golang.org/grpc` is not in the module graph at all** — zero lines in
`go.mod` AND `go.sum`, and `go mod why` answers "main module does not need package
google.golang.org/grpc". The last thing holding it in was the optional Google Cloud
client family, and that surface is gone: `kms/gcp`, `notification/google_pub_sub`,
`remote_storage/gcs` and `replication/sink/gcssink` no longer exist, so the
`cloud.google.com/go/{kms,pubsub,storage}` deps left with them. The single surviving
`cloud.google.com/go/compute/metadata // indirect` arrives via
`viant/toolbox → golang.org/x/oauth2/google` and pulls no grpc.

If a future change reintroduces a grpc-transport SDK, that line comes back — treat its
reappearance in `go.mod` as the signal, not the `.go` imports, which is what made this
easy to miss the first time.

### ZAP listener ports — derive via `pb.ZapPort` (overflow-safe)
The master and IAM services serve ZAP on a port offset from their gRPC port by
`+10000` (i.e. httpPort+20000). That offset is `pb.ZapPort(grpcPort)`, the ONE
place the convention lives — both the client (`ServerAddress.ToMasterZapAddress`/
`ToIamZapAddress`) and the server listeners (`command/master.go`, `command/filer.go`
IAM listener) call it, so they always agree. It is a **rotation of [1,65535]**, not a
bare `grpcPort+10000`: an ephemeral high port (e.g. test ports from
`testutil.AllocateMiniPorts`, up to ~55000 → grpcPort ~65000) would otherwise push
`+10000` past 65535, yield an invalid port, and the master would Fatalf on its ZAP
listener — hanging cluster bring-up. `ZapPort` stays a plain `+10000` for the common
case (grpcPort ≤ 55535) and folds back into range above that, bijectively. Guard:
`pb/server_address_test.go` (`TestZapPort`).

### Test doubles for the deleted server scaffolding
The grpc rip deleted `filer_pb.UnimplementedHanzoFilerServer` / `master_pb.UnimplementedHanzoServer`
(no `mustEmbed`). Test doubles that need the full server method set embed
`filerstub.FilerServer` / `filerstub.MasterServer` from `s3/pb/filerstub` (one shared
base, every method stubbed to an unimplemented error) and override what they exercise —
the same shape `Unimplemented*` had. Doubles that serve over the wire instead embed the
`filerwire.Backend` / `masterwire.Backend` interface and implement the wire-level methods
(decode bytes → encode bytes), e.g. `test/plugin_workers/fake_master.go`. Client fakes
implement `filer_pb.HanzoFilerClient`/`master_pb.HanzoClient` directly: no
`opts ...grpc.CallOption`; streaming methods return `rpc.ServerStream[...]`/`rpc.BidiStream[...]`
(seam in `s3/pb/rpc`), and the fake stream type implements just `Recv`/`Send`/`CloseSend`.
DialOption in tests is `pb.DialOption{}` (the zero value), never `grpc.WithTransportCredentials`.

## Rebrand notes (one way, don't re-litigate)
- `s3` → `s3`: binary + program name in `s3/s3.go` help. Internal package dir `s3/` retained (invisible to users; renaming it would churn 1900+ import paths for no user benefit).
- Display brand `Hanzo` → `Hanzo S3` in user-facing strings only (HTTP `Server` header, version banner, admin title).
- **Wire-protocol identifiers/headers stay `Hanzo*`** (`HanzoSessionTokenHeader`, SSE-S3/KMS key names, RDMA client, etc.) — renaming them breaks S3 compatibility. This is intentional.
- Version: upstream Hanzo 4.34; image injects `COMMIT` via ldflags (empty COMMIT panics `s3 version`).

## Image

`FROM scratch`: the static binary, `/data`, the CA bundle and zoneinfo, running as 65532. The `mount` subcommand shells out to fusermount and is run from a host, never from this image.

## HTTP paths

The admin UI's JSON API (`s3 admin`, and `s3 mini`'s embedded admin) is mounted at
`/v1/` (`s3/admin/handlers/admin_handlers.go`); workers poll `/v1/plugin/status`. The
telemetry server serves `/v1/collect|stats|instances|metrics`. Nothing first-party is
under `/api/` — `TestNoAPIPathPrefix` (`s3/command/v1_prefix_test.go`) fails if one
returns. The S3 protocol (bucket/object paths) is untouched by this and never had a
prefix. The live `server -filer -s3` process runs none of these routes.

## A volume server that goes away, and cleanup pace

- The master ends a heartbeat stream silent for `volumeServerSilence` (four pulses,
  at least 20s); that unregisters the server.
- Uploads go through `operation.UploadToVolume`: a volume or server that cannot take
  the write is not tried again, up to 16 tries in 45s; full or read-only volumes fail
  after two. Replica writes and upload attempts have deadlines. CopyObject's chunk
  upload does not use it yet.
- A breaker for a whole peer probes every 5s.
- `compactionMBps` and `maintenanceMBps` are per server (`util.Pace`), not per volume.
  A commit charges the pace and never sleeps: it holds the volume lock. Erasure
  coding generate and rebuild are unpaced.
- `test/server_away` stops one of three volume servers with SIGSTOP under load.
- A volume server collects heartbeats beside its stream loop, since collecting
  waits on volume locks; while one runs it sends an empty heartbeat each pulse,
  which the master takes nothing from.
- A compaction commit flushes the added needles once, before the commit marker.
- A volume server runs one compaction at a time (`Store.CompactVolume`) and refuses
  the next with `ErrCompacting`, as does a commit or cleanup of a volume being
  compacted. Erasure coding decode compacts its own temporary volume outside this.
- Callers compact through `operation.CompactVolume`: given up after 10 minutes without
  a report, which also stops the server. A server reports every 128 MiB or every
  minute of copying.
- The `VacuumVolumeCompact` stream has no error frame: `svc/volume/compaction.go`
  says started, done, refused or failed in `processed_bytes` 0, -1, -2, -3. An older
  peer sees only an end of stream, as before.
- A vacuum that does not commit on every replica gives a volume that was writable
  back to writers. A failed commit reloads the old files.
- `v.tmpNm` is the compacted needle map and `load` installs it: drop it with the copy.

## Canonical Standards (HIP-1528)
- **Naming**: plain CS/systems nouns only (`db`, `lease`, `id`, `idempotency`, `redact`, `geo`, `meter`, `drain`, `rpc`, `cluster`, `testutil`); ban poetic/thesaurus-Latin names (`locus`, `tenure`, `mint`, `once`, `scrub`, `locate`, `supply`, `plane`, `coord`, `kit`, `seam`, `wire`, `forge`).
- **Data**: 1 DB per service (`<service>.db` SQLite OSS <-> `<service>` Postgres DB on shared `hanzo-sql`) + `org_id` + fail-closed RLS; zero `s_<52>` schemas except lazy-only `base`; heavy append-only data in `hanzo-datastore` + `s3`.
- **Transport**: unified Pure-PQ mTLS 1.3 ZAP `:9999` (`zap://<host>.zt`) + local UDS; zero HTTP consensus or legacy ports; optional external JSON-RPC only (`127.0.0.1:3690` `hanzod`, `:9630` `luxd`, `:2000` `zood`).
- **Coordination**: multi-agent state and runs go through `hanzo-mcp` (`memory`, `tracker`, `agent`/`inbox`, `think`, `research` ledger).
- **Git & CI**: pushes, PRs, issues, reviews, and CI live strictly on Hanzo Factory (`git@git.zt` / `https://factory.hanzo.ai`) — zero GitHub pushes, zero host builds.
- **Project memory**: `LLM.md` is the only tracked agent doc; keep `CLAUDE.md`, `AGENTS.md`, `GEMINI.md`, and `QWEN.md` as local gitignored symlinks to `LLM.md`.
