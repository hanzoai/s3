# Read-only S3 replica audit

Use this offline tool to compare live index metadata on three independent
Linux volume hosts with two replicas per volume. It does not open data
files, change storage, verify payloads, or choose a repair source.

## Build and test

Use Go 1.27.5 and a populated module cache from the repository root.

```sh
export GOPROXY=off GOWORK=off GOTOOLCHAIN=go1.27.5 GOMAXPROCS=2
go test -mod=readonly -race -count=1 -p 2 ./cmd/replica-audit
for arch in amd64 arm64; do
  CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -p 2 -mod=readonly \
    -trimpath -ldflags='-s -w' -o "replica-audit-$arch" ./cmd/replica-audit
done
```

## Collect and compare

Use a trusted, read-only local view of the volume directory. Keep the binary
and all reports outside that directory. Run once per host at roughly the
same time. Assign a distinct node number from 1 through 3 to each host.
Use a newly created private output directory for each audit round.

```sh
umask 077
nice -n 15 ./replica-audit scan -node "$NODE" -dir "$VOLUME_DIR" > "$OUTPUT/$NODE.json"
```

Bring the three private reports to the same offline operator machine. Supply
the expected number of distinct volumes from an independent inventory.

```sh
./replica-audit compare -expect 1692 1.json 2.json 3.json
```

Scan exits 0 for a stable supported inventory and 1 for a complete report
containing unstable or unsupported entries. Either report can be compared.
Compare exits 0 only if all expected volumes have two matching stable
copies. It exits 1 for mismatches, instability, unsupported entries,
incorrect multiplicity, or a count mismatch. Exit 2 means the input, scan
or I/O failed. Discard failed or partial output. The operator must establish
the identity of each host and freshness of the reports. Node numbers are
labels. A count alone cannot establish the exact expected set of volume IDs.

Each scan includes volume numbers, status, aggregate live count, summed
index sizes, and a SHA-256 digest binding the namespace and volume number
to the canonical live index. Comparison prints counts and a list of affected
volume numbers with stable aggregate values in report argument order.
Neither command prints collection names, individual needle IDs or filenames.
Treat reports as internal metadata.

## Interpretation and limits

- Only colocated regular .idx, .dat and .vif files for version 3 with four-byte
  offsets are supported. Replication may be absent, empty, or 010. Confirm
  rack placement independently. The comparator enforces two copies.
- The scanner uses the storage index decoder and in-memory loader's deletion
  rule. The last record for each ID wins. A zero offset or negative size
  deletes it. Zero size at a nonzero offset remains active. The digest is
  over sorted big-endian ID and size pairs, excluding offsets and deleted
  history. The tool checks referenced extents against the data file size.
- A new inventory check detects inode replacement, size changes, mtime
  changes and ctime changes, including equal-length rewrites. Changes
  between host scans remain possible. Repeat the whole round on quiet
  storage before investigating a persistent difference. An index match
  says nothing about payload bytes, checksums or read availability.
- The command processes one volume at a time and reuses a row buffer capped
  at 16 MiB (1,048,576 entries). It refuses larger indexes, partial records,
  remote or erasure-coded metadata and compaction markers.
  Limits are 8,192 volumes, 64 KiB per metadata file and 2 MiB per report.
  Directory inventory and report metadata take additional bounded memory.

Unsupported scan rows include a fixed `Reason`. The comparison's `Reasons`
histogram counts **copies** with diagnostics. Two affected copies still count
as one unsupported volume. Older reports lack reasons and remain comparable.

- `partial_index_row` means a nonintegral 16-byte record count.
- `offset_past_end` means an indexed active record starts at or beyond EOF.
- `truncated_tail` means a record starts before EOF and its declared size,
  header, checksum, timestamp and padding extend beyond EOF. This is a
  bounds finding and does not establish why the record cannot fit.
- Extent checks cover all nondeleted writes, including superseded writes.
  They use the four-byte offset multiplied by eight in 64-bit arithmetic.
  The server may retry a size mismatch at an offset 32 GiB higher. Only
  reading payload headers can distinguish wrapped offsets. This audit makes
  no assertion about which copy would serve a read.
- Zero-sized entries with nonzero offsets remain in the live index even
  though some compaction paths omit them. Runtime TTL, cookies and actual
  payload checksums cannot be inferred from index metadata.

## Sorted replica indexes

Read-only volumes can use a sorted table alongside the append log.
`NewSortedFileNeedleMap` normally reuses a strictly newer table and
regenerates an older or equal one. An offline audit cannot know which view
a running process uses. It always requires the append log and checks any
sorted table independently by streaming it in key order. Both files must
remain stable throughout the observation.

The sorted table must have strictly increasing keys and nonzero offsets.
In-place tombstones (-1) retain their original key and offset. After excluding
those tombstones, every live key, size and local offset must match the replayed
log. Offsets still do not enter the cross-replica digest. Empty sorted tables
are valid only with an empty live set. Each table has the same row cap as
the log and shares its 16 MiB working buffer.

`sorted_newer_mismatch` and `sorted_stale_mismatch` mean the local views
disagree. The latter includes equal timestamps. Both remain unsupported.
Malformed or unreadable tables are also unsupported. A changed table
invalidates the observation as unstable. A diagnostic is never an instruction
to regenerate, delete or promote a copy.
