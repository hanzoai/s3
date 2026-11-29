# S3 API conformance smoke test

This test uses the Go SDK against a disposable Hanzo S3 server. It verifies
bucket create, head, list, and delete; a two-part upload, full download and
ETags; cross-part and suffix byte ranges; HTTP 416 for an out-of-bounds range;
and presigned PUT and GET for an escaped object key. Each run creates a unique
bucket and cleans up its objects and any incomplete upload.

From the repository root, use the Go version declared in `go.mod` and start a
local server with the bundled test credentials:

```sh
work_dir=$(mktemp -d)
mkdir "$work_dir/data"
CGO_ENABLED=0 go build -o "$work_dir/s3" ./s3
"$work_dir/s3" server -ip=127.0.0.1 -ip.bind=127.0.0.1 \
  -s3 -s3.port=9000 -s3.config="$PWD/test/s3/delete/test_s3.json" \
  -dir="$work_dir/data"
```

Once the gateway is listening, run this from a second terminal at the repo root:

```sh
S3_CONFORMANCE_ENDPOINT=http://127.0.0.1:9000 \
  AWS_ACCESS_KEY_ID=admin AWS_SECRET_ACCESS_KEY=admin \
  go test -count=1 -v ./test/s3/conformance
```

The test skips when `S3_CONFORMANCE_ENDPOINT` is unset and requires a literal
loopback HTTP origin when set. It uses the supplied test credentials and ignores
HTTP proxy settings. Stop the server and remove its temporary directory after the
run.

## Run against the published image

If you cannot build the server from source, you can test the published Linux
image. Download the image before starting the isolated container. Build the
test binary for the same architecture as the container.

```sh
image=ghcr.io/hanzoai/s3:latest
docker pull "$image"
work_dir=$(mktemp -d)
install -m 0644 test/s3/delete/test_s3.json "$work_dir/s3.json"
CGO_ENABLED=0 go test -c -o "$work_dir/conformance.test" ./test/s3/conformance
docker run -d --pull=never --network none --tmpfs /tmp --name s3-conformance \
  --mount "type=bind,source=$work_dir/s3.json,target=/s3-test.json,readonly" \
  "$image" server -ip=127.0.0.1 -ip.bind=127.0.0.1 -s3 -s3.port=9000 \
  -s3.config=/s3-test.json -dir=/data
docker cp "$work_dir/conformance.test" s3-conformance:/conformance.test
docker exec -e S3_CONFORMANCE_ENDPOINT=http://127.0.0.1:9000 \
  -e AWS_ACCESS_KEY_ID=admin -e AWS_SECRET_ACCESS_KEY=admin \
  s3-conformance /conformance.test -test.v
docker rm -fv s3-conformance
```

Wait for the gateway to listen before running the test binary. This runs the
test inside the server's network namespace, so the gateway needs no published port.
