# syntax=docker/dockerfile:1

FROM golang:1.24-bookworm AS dev

WORKDIR /workspace

ENV GOMODCACHE=/go/pkg/mod \
    GOCACHE=/cache/go-build

RUN mkdir -p /go/pkg/mod /cache/go-build /workspace \
    && chmod -R 777 /go/pkg/mod /cache/go-build

FROM dev AS builder

ARG GOPROXY
ENV GOPROXY=${GOPROXY}

COPY go.mod go.sum* ./
RUN go mod download

COPY . .
RUN go build -trimpath -o /out/vela ./cmd/vela \
    && go build -trimpath -o /out/watcher ./cmd/watcher

FROM debian:bookworm-slim AS runtime

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --create-home --shell /usr/sbin/nologin vela \
    && mkdir -p /data/indexes /config /kbs \
    && chown -R vela:vela /data

COPY --from=builder /out/vela /usr/local/bin/vela

USER vela
WORKDIR /home/vela

ENTRYPOINT ["vela"]

FROM debian:bookworm-slim AS watcher

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates git curl \
    && rm -rf /var/lib/apt/lists/* \
    && git config --system safe.directory '*'

COPY --from=builder /out/watcher /usr/local/bin/watcher

WORKDIR /kbs

ENTRYPOINT ["watcher"]
