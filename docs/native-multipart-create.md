# Native create-only multipart publication

Use `CompleteMultipartUploadIfAbsent` (ZAP method 15) for create-only publication. Legacy method 12 replaces a destination. Never fall back to it after an unsupported-method response, a timeout, or a conflict.

## Release order

1. Keep create-only callers paused. Verify the signed OCI digest, both supported architectures and full revision of the gateway and filer builds. Run the object, wire and filer transaction tests from the release revision.
2. Upgrade all potential owner filers first. A gateway sends a native ZAP `REQUIRE_DIRECTORY` guard (uint32 operation 4) **before** the destination PUT. Both use the same owner lock as abort. The owner checks destination absence and staging directory existence. An old filer rejects the first operation before it can apply PUT. The protobuf schema reserves 4 to avoid collisions with the ZAP operation.
3. Upgrade every gateway, including the abort path. For colocated services, complete the entire fleet rollout before enabling callers. Do not issue work across a mixed fleet. Legacy abort can delete published chunks after a lost completion reply.
4. Confirm one stable, agreed owner per route, synchronized metadata, and no handoff in progress. The gateway refuses known handoffs. Its bounded prior-owner window cannot prove replication progress or exclude split ownership. Verify on an isolated test key that two distinct uploads yield one winner and that aborting the loser leaves the winning bytes intact through every reader.
5. Enable callers that explicitly use method 15. Use unique upload IDs per writer and stop writing parts before completion. On ambiguous responses, reconcile against the intended object length and full content digest before declaring success. A conflict alone does not identify the winner. Never replace or delete the destination to resolve ambiguity.

## Rollback

Pause new callers and drain in-flight operations before reverting any service. Reconcile ambiguous publications while the guarded gateways are available. Preserve unresolved staging and destination data. Do not send unresolved aborts to legacy gateways. Roll back gateways before filers using the previous verified digests. Leave method 15 disabled until the release checks pass again.

## Local checks

Run with synthetic storage and test identities.

```sh
go test -count=1 ./s3/svc/object ./s3/wire/object
go test -race -count=1 -run '^TestMultipartCreateOnly' ./s3/svc/object ./s3/wire/object
go test -count=1 -run '^Test(ObjectTransaction|WriteCondition)' ./s3/server
```
