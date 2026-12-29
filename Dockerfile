# syntax=docker/dockerfile:1
# Hanzo S3 — S3-compatible object storage (Hanzo engine).
# Builds the `s3` binary from hanzo.ai/s3 (rebranded Hanzo).
FROM --platform=$BUILDPLATFORM golang:1.27.1-alpine AS build
ENV GOTOOLCHAIN=auto
ENV GOPRIVATE=hanzo.ai/*,zap-proto.io/*,github.com/hanzoai/*,github.com/luxfi/*
RUN apk add --no-cache git
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=secret,id=gh_token \
    --mount=type=cache,target=/go/pkg/mod \
    if [ -s /run/secrets/gh_token ]; then \
      export GIT_CONFIG_COUNT=1 \
             GIT_CONFIG_KEY_0="url.https://x-access-token:$(cat /run/secrets/gh_token)@github.com/.insteadOf" \
             GIT_CONFIG_VALUE_0="https://github.com/"; \
    fi; \
    go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=unknown
ARG REVISION=${COMMIT}
ARG GIT_VERSION
RUN --mount=type=secret,id=gh_token \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    if [ -s /run/secrets/gh_token ]; then \
      export GIT_CONFIG_COUNT=1 \
             GIT_CONFIG_KEY_0="url.https://x-access-token:$(cat /run/secrets/gh_token)@github.com/.insteadOf" \
             GIT_CONFIG_VALUE_0="https://github.com/"; \
    fi; \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags "-s -w -X hanzo.ai/s3/s3/util/version.COMMIT=${REVISION} -X hanzo.ai/s3/s3/util/version.releaseVersion=${GIT_VERSION}" \
      -o /out/s3 ./s3

# One directory in an empty image: the static binary and the data directory it
# serves. The `mount` subcommand shells out to fusermount and has no place in a
# server image; run it from a host that has one.
FROM alpine:3.22 AS root
RUN apk add --no-cache ca-certificates tzdata && mkdir -p /data && chown 65532:65532 /data

FROM scratch
ARG COMMIT=unknown
ARG REVISION=${COMMIT}
LABEL org.opencontainers.image.revision="${REVISION}"
LABEL org.opencontainers.image.title="Hanzo S3" \
      org.opencontainers.image.description="S3-compatible object storage (Hanzo engine)" \
      org.opencontainers.image.source="https://github.com/hanzoai/s3" \
      org.opencontainers.image.vendor="Hanzo AI" \
      org.opencontainers.image.licenses="Apache-2.0"
COPY --from=root /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=root /usr/share/zoneinfo /usr/share/zoneinfo
COPY --from=root --chown=65532:65532 /data /data
COPY --from=build /out/s3 /usr/bin/s3
USER 65532:65532
VOLUME /data
EXPOSE 9000 9333 8080 8888 18901
ENTRYPOINT ["/usr/bin/s3"]
CMD ["server", "-s3", "-s3.port=9000", "-s3.zap.port=18901", "-dir=/data"]
