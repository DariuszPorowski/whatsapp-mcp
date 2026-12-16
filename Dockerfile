# syntax=docker/dockerfile:1
FROM docker.io/library/golang:1.27.5-bookworm AS build
WORKDIR /src
COPY --link go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY --link internal/ ./internal/
COPY --link cmd/whatsapp-mcp/ ./cmd/whatsapp-mcp/
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /whatsapp-mcp ./cmd/whatsapp-mcp

FROM docker.io/library/debian:bookworm-slim AS runtime
LABEL org.opencontainers.image.source="https://github.com/DariuszPorowski/whatsapp-mcp"
WORKDIR /app
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked --mount=type=cache,target=/var/lib/apt,sharing=locked \
    apt-get update && apt-get install -y --no-install-recommends ffmpeg ca-certificates && \
    groupadd -g 10001 whatsapp && useradd -m -u 10001 -g whatsapp whatsapp && \
    install -d -m 0700 -o whatsapp -g whatsapp /data
COPY --link --from=build /whatsapp-mcp /usr/local/bin/whatsapp-mcp
ENV WHATSAPP_STORE_DIR=/data
USER 10001:10001
ENTRYPOINT ["whatsapp-mcp"]
