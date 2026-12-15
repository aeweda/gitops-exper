# syntax=docker/dockerfile:1

# The build stage runs on the builder's own platform and cross-compiles, so
# multi-arch builds need no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS build
WORKDIR /src
# Standard library only, so there is no go.sum and nothing to download.
COPY go.mod ./
COPY *.go ./
COPY static/ ./static/
ARG TARGETOS TARGETARCH
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/web .

# Unit tests: docker build --target test .
FROM build AS test
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go vet ./... && go test -race -count=1 ./...

# Static binary on distroless, with the page embedded: no shell, no package
# manager, nothing written at runtime, so a read-only root filesystem and any
# UID work as they are.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/web /web
# Numeric so runAsNonRoot can be verified. GID 0 is the OpenShift convention for
# arbitrary UIDs; OpenShift replaces the UID and keeps group 0.
USER 65532:0
EXPOSE 8080
ENTRYPOINT ["/web"]
