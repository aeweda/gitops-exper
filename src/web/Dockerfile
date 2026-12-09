# syntax=docker/dockerfile:1

# The build stage runs on the builder's own platform and cross-compiles, so
# multi-arch builds need no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.4-trixie@sha256:0265811751813d84b20ece57dc7af6c2f9832595c5e8dc3d138f05aca9f9bf28 AS build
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
