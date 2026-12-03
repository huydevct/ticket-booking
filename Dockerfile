# syntax=docker/dockerfile:1.7
#
# One image per service, holding every command of that service (api, worker, migrate, mockbank):
#
#   docker buildx build --build-arg SERVICE=booking --build-arg VERSION=$(git rev-parse --short=12 HEAD) \
#     -t ticket-booking/booking:dev .
#
# Kubernetes picks the command with `command: ["/app/worker"]`; the default is the API.
# Base images are pinned by digest: a tag can be moved, a digest cannot (bump them deliberately).

ARG GO_IMAGE=golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280
ARG RUNTIME_IMAGE=gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

# The build runs on the builder's own platform and cross-compiles (no QEMU emulation for arm64).
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
ARG SERVICE
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
# GOWORK=off: build the service with its own go.mod; its replace directives point at pkg and gen/go,
# so the other modules of the workspace (loadtest, other services) are not needed in the context.
ENV GOWORK=off CGO_ENABLED=0 GOFLAGS=-trimpath

# Dependencies first: this layer is reused until a go.mod/go.sum changes.
COPY pkg/go.mod pkg/go.sum pkg/
COPY gen/go/go.mod gen/go/go.sum gen/go/
COPY services/${SERVICE}/go.mod services/${SERVICE}/go.sum services/${SERVICE}/
RUN --mount=type=cache,target=/go/pkg/mod \
    cd services/${SERVICE} && go mod download

COPY pkg/ pkg/
COPY gen/go/ gen/go/
COPY services/${SERVICE}/ services/${SERVICE}/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    cd services/${SERVICE} && \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build \
      -ldflags="-s -w -X github.com/huydevct/ticket-booking/pkg/tracing.Version=${VERSION}" \
      -o /out/ ./cmd/...

# distroless/static: no shell, no package manager, CA certificates and tzdata only; runs as
# uid 65532 ("nonroot"). The binaries are static (CGO_ENABLED=0), so nothing else is needed.
FROM ${RUNTIME_IMAGE}
ARG SERVICE
ARG VERSION=dev
LABEL org.opencontainers.image.source="https://github.com/huydevct/ticket-booking" \
      org.opencontainers.image.title="ticket-booking-${SERVICE}" \
      org.opencontainers.image.revision="${VERSION}"
COPY --from=build /out/ /app/
USER 65532:65532
ENTRYPOINT ["/app/api"]
