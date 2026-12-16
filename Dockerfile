# syntax=docker/dockerfile:1
FROM docker.io/library/golang:1.27.5-bookworm AS bridge
WORKDIR /src
COPY --link bridge/go.mod bridge/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY --link bridge/main.go ./
COPY --link bridge/internal/bridge/*.go ./internal/bridge/
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /bridge .

FROM ghcr.io/astral-sh/uv:0.13.15 AS uv
FROM docker.io/library/python:3.11.17-slim-bookworm AS python
WORKDIR /app
COPY --link --from=uv /uv /usr/local/bin/uv
COPY --link mcp-server/pyproject.toml mcp-server/uv.lock ./
RUN --mount=type=cache,target=/root/.cache/uv uv sync --locked --no-dev --no-install-project --link-mode copy

FROM docker.io/library/python:3.11.17-slim-bookworm AS runtime
LABEL org.opencontainers.image.source="https://github.com/DariuszPorowski/whatsapp-mcp"
WORKDIR /app
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked --mount=type=cache,target=/var/lib/apt,sharing=locked \
    apt-get update && apt-get install -y --no-install-recommends ffmpeg ca-certificates && \
    groupadd -g 10001 whatsapp && useradd -m -u 10001 -g whatsapp whatsapp && \
    install -d -m 0700 -o whatsapp -g whatsapp /data
COPY --link --from=bridge /bridge /usr/local/bin/bridge
COPY --link --from=python /app/.venv /app/.venv
COPY --link mcp-server/main.py mcp-server/whatsapp.py mcp-server/audio.py ./
ENV WHATSAPP_STORE_DIR=/data PYTHONDONTWRITEBYTECODE=1 PATH="/app/.venv/bin:$PATH"
USER 10001:10001
ENTRYPOINT ["bridge"]
