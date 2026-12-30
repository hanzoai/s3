<p align="center"><img src=".github/hero.svg" alt="s3" width="880"></p>

# Hanzo S3

[![Open in Hanzo](https://hanzo.app/badges/open-in-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/s3&ref=main&action=open) [![Edit with Hanzo](https://hanzo.app/badges/edit-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/s3&ref=main&action=edit) [![Deploy with Hanzo](https://hanzo.app/badges/deploy-with-hanzo.svg)](https://hanzo.app/dev/open?repo=github.com/hanzoai/s3&ref=main&action=deploy)

Hanzo S3 is S3-compatible distributed object storage: a master, volume servers, a filer and
an S3 gateway, all in one Go binary called `s3`, with Pure-PQ mTLS 1.3 (`ML-KEM-1024` +
FIPS 204 `ML-DSA-65`) and Pure Native Binary ZAP (`0x82`/`0x83`/`0x84`) over the `.zt`
Zero-Trust fabric (`hanzo-dns` + RNS discovery).

[hanzo.ai/s3](https://hanzo.ai/s3) · [docs.hanzo.ai/docs/s3](https://docs.hanzo.ai/docs/s3) · [platform.hanzo.ai](https://platform.hanzo.ai)

## Install

Every release is an image, tagged `v<X.Y.Z>`:

```bash
docker pull ghcr.io/hanzoai/s3:v1.0.65
```

Or build the `s3` binary from a clone (canonical Factory SSH over Hanzo ZT: `git@git.hanzo.zt:hanzoai/s3.git`):

```bash
git clone https://git.hanzo.ai/hanzoai/s3
cd s3 && go build -o s3 ./s3
```

On macOS, if a downloaded binary is quarantined: `xattr -d com.apple.quarantine ./s3`.

## First run

`s3 mini` brings up the whole stack — master, volume, filer, S3 gateway — with credentials
and a bucket already created:

```bash
AWS_ACCESS_KEY_ID=admin \
AWS_SECRET_ACCESS_KEY=secret \
S3_BUCKET=my-bucket \
s3 mini -dir=/data
```

The same run in Docker:

```bash
docker run --tmpfs /tmp:rw,mode=1777 -p 8333:8333 \
  -e AWS_ACCESS_KEY_ID=admin \
  -e AWS_SECRET_ACCESS_KEY=secret \
  -e S3_BUCKET=my-bucket \
  ghcr.io/hanzoai/s3 mini -dir=/data
```

`mini` is what reads `S3_BUCKET` and what listens on 8333. The image's default
command is `server -s3 -s3.port=9000`, which serves S3 on 9000 and creates no
bucket — so name `mini` explicitly, or map 9000 and create the bucket yourself.

Point any S3 client at it:

```python
import boto3

s3 = boto3.client(
    "s3", endpoint_url="http://localhost:8333",
    aws_access_key_id="admin", aws_secret_access_key="secret",
    region_name="us-east-1",
)
s3.put_object(Bucket="my-bucket", Key="hello.txt", Body=b"hi")
print(s3.get_object(Bucket="my-bucket", Key="hello.txt")["Body"].read())
```

What `s3 mini` starts:

| Service | Address |
| --- | --- |
| S3 endpoint | http://localhost:8333 |
| Master UI | http://localhost:9333 |
| Volume server | http://localhost:9340 |
| Filer UI | http://localhost:8888 |
| WebDAV | http://localhost:7333 |
| Iceberg REST catalog | http://localhost:8181 |
| Admin UI | http://localhost:23646 |

`S3_BUCKET` takes a comma-separated list. `S3_TABLE_BUCKET` creates S3 Tables (Iceberg)
buckets. Leave the AWS keys out and the S3 gateway runs unauthenticated, which is fine for
local development and nothing else.

## Running it for real

`s3 mini` is one process for convenience. In a cluster over the `.zt` Zero-Trust fabric
(`hanzo-dns` + RNS discovery), components communicate over fail-closed Pure-PQ mTLS 1.3
(`ML-KEM-1024` + `ML-DSA-65`, CA `/etc/hanzo/pki/ca.crt`, NIST P-256 banned) and Pure
Native Zero-Copy Binary PQ ZAP (`0x82` OpRequest / `0x83` OpResponse / `0x84` StreamFrame;
zero gRPC, zero `ZAP-HTTP`, zero `zap-stream/1`):

```bash
s3 master -mdir=/data/master -port.zap=19333
s3 volume -dir=/data/vol1 -master=s3-master.zt:9333 -port=8081 -port.zap=18081
s3 filer  -master=s3-master.zt:9333 -port.zap=18888
s3 s3     -filer=s3-filer.zt:8888 -port=18901 -s3.zap-edge.port=18902
```

Canonical Pure-PQ ZAP ports and flags (replacing legacy `-*.port.grpc` flags):

| Listener / Flag | Env / Default | Protocol |
| --- | --- | --- |
| `-port.zap` (and `-master.port.zap`, `-volume.port.zap`, `-filer.port.zap`, `-s3.port.zap`, `-admin.port.zap`) | component-specific | Internal Pure-PQ binary ZAP RPC (zero gRPC) |
| `-s3.zap-edge.port` | `S3_ZAP_EDGE_PORT` / `:18902` (auto-enabled when `HANZO_PQ_TLS_DIR` certs exist) | Pure Native Binary PQ ZAP S3 API (`0x82`/`0x83`/`0x84`, streaming >64 KiB) |
| `:18901` | `zap+pq://s3.zt:18901` | Pure-PQ native binary ZAP object/filer service |
| Quasar coordination | `:9182` | Native Quasar consensus over Pure-PQ ZAP (zero `etcd`/`kine`) |

Strict Pure-PQ is the default: plaintext S3 HTTP (`:9000` / `:8333`) is disabled unless
explicitly opted in via `S3_ALLOW_PLAINTEXT_HTTP=true`. Clients inside the mesh address
`zap+pq://s3.zt:18902` (S3 API) or `zap+pq://s3.zt:18901` (native object/filer service)
with `/etc/hanzo/pki/ca.crt`.

Add volume servers to add capacity — each one registers with the master and starts taking
writes. `s3 -h` lists every command; `s3 <command> -h` lists its flags. `s3 scaffold`
writes starter config files.

## Console

`s3 admin` serves the web console on port 23646 — cluster topology, volume and collection
management, a file browser, users, policies and service accounts, and scheduled maintenance:

```bash
s3 admin -master=<master_host>:9333 -adminPassword=<password> -dataDir=/var/lib/s3-admin
```

Leave `-adminPassword` unset and the console runs with no authentication, so set one
anywhere it is reachable. `-readOnlyUser`/`-readOnlyPassword` add a view-only account.
`-dataDir` persists console configuration and maintenance state across restarts.

For administration from a terminal, `s3 shell` is an interactive shell over the same
cluster: buckets and their lifecycle, quota, versioning and object lock; IAM users, groups,
policies, access keys and service accounts; volumes, erasure coding, the filer tree and
remote tiering. `help` lists them all.

Beyond the S3 API, the filer gives you POSIX-shaped directories over HTTP, FUSE mounting
(`s3 mount`), WebDAV, cross-cluster replication (`s3 filer.sync`), tiering to remote object
stores, erasure coding for warm data, and a built-in Iceberg REST catalog so Spark, Trino,
DuckDB and friends can read tables without a separate metastore. Kubernetes manifests are
in [`k8s/`](k8s/), Docker Compose files in [`docker/`](docker/).

## Clients

Any S3 client works. Ours for Go is [`hanzos3/go`](https://github.com/hanzos3/go),
module `github.com/hanzos3/go`. This repository is the server.

## One name

The product is **Hanzo S3**. The source repo `hanzoai/storage` redirects here — a rename,
not a separate product. "Hanzo Storage" in our copy is stale wording, not a second server.

`hanzoai/storage-go` and `hanzoai/s3-go` were earlier names for the Go client and are
**deleted, not redirected** — a Go module path cannot redirect, so anything still pinning
them fails to resolve. `github.com/hanzos3/go` is the one that exists.

## Docs & Links

- [hanzo.ai/s3](https://hanzo.ai/s3) — Hanzo S3 product page
- [docs.hanzo.ai/docs/s3](https://docs.hanzo.ai/docs/s3) — Hanzo S3 documentation
- [platform.hanzo.ai](https://platform.hanzo.ai) — Hanzo Platform console
- [`LLM.md`](LLM.md) — architecture, the filer metadata store, Pure-PQ ZAP transport, and platform integration

## Provenance

hanzoai/s3 is Hanzo's native object store, Apache-2.0. The binary is `s3` and every import
path is `github.com/hanzoai/s3`. The storage design follows Facebook's Haystack paper, with
erasure coding after f4. Third-party copyright notices the source carries are listed in
[`NOTICE`](NOTICE). Two support libraries keep their own licences: `hanzoai/goexif`
(BSD-2-Clause) and `hanzoai/go-fuse` (BSD-3-Clause).

## License

Apache-2.0 — see [LICENSE](LICENSE).

## Hanzo HA & Quasar Consensus architecture

Production requires a coordinated master peer group, redundant filers and gateways, durable metadata and replicated volumes across failure domains. Hanzo HA (`hanzoai/ha`, backed by native Quasar consensus from `lux.network/consensus/protocol/quasar` over Pure-PQ binary ZAP on `:9182`, zero `etcd`/`kine`) coordinates placement and lifecycle; Rendezvous hashing in `hanzoai/ha` is for placement preferences only while Quasar consensus provides fenced ownership over the `.zt` mesh (`hanzo-dns` + RNS discovery). Hanzo Ingress (`hanzoai/ingress`) handles L4/L7 routing. Delegate internal roles to native S3 elections explicitly and do not impose one global object writer. Qualify object and metadata recovery and partition behavior. See [HIP-0125](https://git.hanzo.ai/hanzoai/hips/src/branch/main/HIPs/hip-0125-consensus-plugin-placement-platform.md). This is the target integration contract, not a claim of shipped implementation.
