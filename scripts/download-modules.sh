#!/bin/sh
# The same pinned modules bootstrap the gate and both native builders.
set -eu
export GOWORK=off GONOPROXY=none GOSUMDB=sum.golang.org GONOSUMDB='hanzo.ai/*,zap-proto.io/*'
export GIT_TERMINAL_PROMPT=0
before=$(sha256sum go.mod go.sum)
# The Hanzo and ZAP modules must come from the public Hanzo namespace.
# Only consult the public Go proxy after those archives are in the local cache.
awk '$1 ~ /^(hanzo[.]ai|zap-proto[.]io)\// && $2 ~ /^v/ {print $1 "@" $2}' go.mod |
    GOPROXY=https://pkg.hanzo.ai/v1/packages/hanzoai/go xargs -r go mod download
GOPROXY=https://proxy.golang.org go mod download
test "$before" = "$(sha256sum go.mod go.sum)" || {
    echo 'module graph changed during download' >&2
    exit 1
}
GOPROXY=off go mod verify
