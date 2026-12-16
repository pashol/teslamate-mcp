FROM golang:1.27.4-alpine AS builder
ARG VERSION=dev
ARG COMMIT=
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY main.go tools.go drive.go aggregate.go stats.go costs.go tools.json oauth.go oidc.go store.go consent.html ./
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags "-X main.version=${VERSION} -X main.commit=${COMMIT}" -o /teslamate-mcp .

FROM alpine:3.23
ARG VERSION=dev
LABEL org.opencontainers.image.version=${VERSION}
RUN apk add --no-cache ca-certificates \
    && mkdir -p /var/lib/teslamate-mcp \
    && chown 10001:10001 /var/lib/teslamate-mcp \
    && chmod 0700 /var/lib/teslamate-mcp
COPY --from=builder /teslamate-mcp /usr/local/bin/
USER 10001:10001
EXPOSE 8000
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
    CMD ["teslamate-mcp", "healthcheck"]
CMD ["teslamate-mcp"]
