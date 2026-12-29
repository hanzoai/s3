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

## Private three-host classification

The optional `stream` and `classify` modes distinguish live, explicitly deleted
and absent entries without transferring raw IDs, sizes or collection names.
Only use on trusted operators' Linux processes over private authenticated
binary channels. A trusted controller must connect all four processes
concurrently. Use a fresh random 32-byte session from the operating system
for each comparison. Supply identical bytes to **each** stdin by pipe or
socket and close the write end immediately. Never use arguments, environment
variables, logs, temp files, or a terminal for session bytes or binary output.

1. On each host, run `replica-audit stream -node N -dir DIR -expect V`.
   Assign a different N from 1 through 3. V is the expected global number
   of distinct volumes. Forward each stdout directly through its own pipe.
2. Run `replica-audit classify -expect V` with the three producer outputs
   as inherited descriptors 3 (node 1), 4 (node 2), and 5 (node 3).
   Keep stderr separate. Close unused pipe ends. Enforce a controller
   deadline and cancel all peers if any producer fails or a pipe stalls.
3. Require successful producer exits and a complete classifier response.
   No counts are released before all three stream trailers and EOFs verify.
   Exit 0 means matching live metadata. Exit 1 indicates a live difference.
   Exit 2 means invalid input, topology, session, incomplete evidence or I/O
   failure. Discard output from any failed round.

Default policy requires all copies to be stable and supported. To exclude a
known set of older/equal sorted-table disagreements, pass `-expect-stale K`
to all four processes. K must equal the number of distinct affected volumes.
Only stable `sorted_stale_mismatch` can be excluded. Other unsupported or
changed copies invalidate the round. An excluded pair contributes to
`Unsupported` and `UnsupportedIDs` with **no** classification counts. Exit 3
signals this partial result, even if `Different` is nonzero. Check the exact
numeric exclusions against the independent inventory. A count alone cannot
prove the same affected set.

For each verified volume, A and B are node numbers in ascending order.
`LiveDeleted` means live on A and explicitly deleted on B, while
`AbsentLive` means absent on A and live on B. `EqualLive` and `ConflictSize`
compare sizes for shared live IDs. Tombstone-only differences do not change
the live comparison. Absence cannot distinguish a discarded tombstone from
a key never written. This tool cannot establish data equality or authority.

The binary protocol uses per-session HMAC-SHA-256, with separate 128-bit
tags for volume identity, ID and live size. A reserved zero size tag marks
an explicit deletion. A full stream MAC binds each ordered sequence to its
node slot and expected counts. The MAC cannot attest who ran a producer.
The channels carry sensitive ephemeral metadata and must stay private.
Producers reuse a 32 MiB token buffer alongside the row buffer. The consumer
merges three ordered streams with bounded buffers and holds only aggregate
volume results. Each latest index state costs 32 wire bytes plus framing.
No object contents or persistent per-key evidence are produced.

### Exact partial coverage

After independently verifying the whole inventory, use `-only` on all three
`stream` commands and on `classify` to compare just the selected pairs.
For example, for a prevalidated list of 439 numeric volume numbers, supply
`-expect 439 -only "$CSV"` on each process. The list must be strictly
ascending positive decimal uint32 values separated only by commas, with
no padding, spaces or ranges. The upper bound is 8,192 IDs. Never pass
needle IDs. These volume numbers are visible as command arguments.

Selection forbids the stale exception. All four processes must supply the
same list, which is bound to the session. Every requested ID must occur
exactly twice across the three nodes. Even a node with no selected volumes
must supply a complete authenticated stream from a recognized inventory.
The initial and final inventories filter to selected IDs before reading file
metadata. Changes to unrelated indexes do not affect the result. Directory
enumeration still fails closed on ambiguous file names or concurrent changes
during an inventory pass. Selected additions, removals, modifications,
unsupported states and rotation invalidate the round.

A selected report includes `"Coverage":"selected_only"` and `"Partial":true`.
Its volume list is exactly the requested set in ascending order. `Total`,
`Matched`, `Different` and exit status describe only those pairs. This mode
cannot establish the health or completeness of the rest of the store.
