# syntax=docker/dockerfile:1
# Multi-stage build → ~15MB static binary.
# Stage 1: build
FROM golang:1.27.4-alpine AS build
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
# Base tags are mutable; pin by digest in a release pipeline. Kept as a
# readable tag here so a local build never breaks on a stale digest.
FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/server /server
EXPOSE 8080
USER nonroot:nonroot
# The binary probes its own /healthz; compose overrides this too.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/server", "--healthcheck"]
ENTRYPOINT ["/server"]
