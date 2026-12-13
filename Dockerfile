# syntax=docker/dockerfile:1
# Multi-stage build → ~15MB static binary.
# Stage 1: build
FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
WORKDIR /src

# Cache deps separately.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION=dev
ARG TARGETARCH=amd64
ENV CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH}
RUN go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o /out/server ./cmd/server

# Stage 2: runtime
# Runtime base is digest-pinned so a compromised/mutated tag cannot change
# the bytes shipped in a release.
FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/server /server
EXPOSE 8080
USER nonroot:nonroot
# The binary probes its own /healthz; compose overrides this too.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/server", "--healthcheck"]
ENTRYPOINT ["/server"]
