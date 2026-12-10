# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM docker.io/library/node:24-alpine AS ui
WORKDIR /src/web
RUN corepack enable && corepack prepare pnpm@12.9.0 --activate
COPY web/package.json web/pnpm-lock.yaml web/pnpm-workspace.yaml ./
RUN --mount=type=cache,id=pnpm,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile
COPY web/ ./
RUN pnpm build

FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.25-alpine AS builder
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ENV GOTOOLCHAIN=auto
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download
COPY . ./
COPY --from=ui /src/internal/webui/dist ./internal/webui/dist
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
        -ldflags="-s -w -X main.version=${VERSION}" \
        -o /out/telecine ./cmd/telecine

FROM docker.io/library/alpine:3.24
ARG TARGETARCH
ARG VENDOR=nklmilojevic
ARG VERSION=dev

USER root
WORKDIR /app

RUN \
    apk add --no-cache --upgrade \
        bash \
        ca-certificates \
        catatonit \
        ffmpeg \
        tzdata \
    && mkdir -p /app/bin /config \
    && rm -rf /tmp/*

COPY --from=builder /out/telecine /app/bin/telecine
COPY entrypoint.sh /entrypoint.sh

RUN \
    chown -R root:root /app /entrypoint.sh \
    && chmod 755 /app /app/bin /app/bin/telecine /entrypoint.sh \
    && chown nobody:nogroup /config

USER nobody:nogroup
WORKDIR /config
ENV TELECINE_DATA_DIR=/config
VOLUME ["/config"]
EXPOSE 8080 8989

ENTRYPOINT ["/usr/bin/catatonit", "--", "/entrypoint.sh"]
