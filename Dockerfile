FROM golang:1.27.4-alpine AS builder
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY main.go tools.go tools.json ./
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -mod=readonly -trimpath -o /teslamate-mcp .

FROM python:3.13-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    PIP_NO_CACHE_DIR=1
WORKDIR /app
COPY pyproject.toml ./
COPY src ./src
ARG INSTALL_OAUTH=false
RUN if [ "$INSTALL_OAUTH" = "true" ]; then pip install '.[oauth]'; else pip install .; fi \
    && useradd --uid 10001 --no-create-home --shell /usr/sbin/nologin mcp \
    && if [ "$INSTALL_OAUTH" = "true" ]; then \
         install -d -m 0700 -o mcp -g mcp /var/lib/teslamate-mcp; \
       fi
COPY --from=builder /teslamate-mcp /usr/local/bin/
USER 10001:10001
EXPOSE 8000
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD ["teslamate-mcp", "healthcheck"]
CMD ["teslamate-mcp"]
