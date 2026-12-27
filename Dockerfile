# syntax=docker/dockerfile:1

FROM node:22-bookworm-slim AS web-build
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run typecheck && npm run build

FROM golang:1.26-bookworm AS go-build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=web-build /src/web/dist ./web/dist
ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -tags webui -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/workbuddy ./cmd/gateway

FROM debian:bookworm-slim AS runtime
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 workbuddy \
    && useradd --uid 10001 --gid workbuddy --no-create-home --shell /usr/sbin/nologin workbuddy \
    && install -d -o 10001 -g 10001 /data
COPY --from=go-build --chown=10001:10001 /out/workbuddy /usr/local/bin/workbuddy
ENV WG_ADMIN_ADDR=0.0.0.0:8080 \
    WG_API_ADDR=0.0.0.0:8081 \
    WG_DATA_DIR=/data
EXPOSE 8080 8081
USER 10001:10001
VOLUME ["/data"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD curl --fail --silent --show-error http://127.0.0.1:8080/health || exit 1
ENTRYPOINT ["/usr/local/bin/workbuddy"]
