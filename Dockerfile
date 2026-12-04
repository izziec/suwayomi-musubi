# syntax=docker/dockerfile:1

# modernc.org/sqlite is pure Go, so CGO stays off and the binary is static.
FROM golang:1.27-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /suwayomi-musubi .

FROM alpine:3.23

# CA certificates, for reaching Suwayomi or an OIDC provider over HTTPS.
RUN apk add --no-cache ca-certificates && mkdir -p /data

COPY --from=builder /suwayomi-musubi /usr/local/bin/suwayomi-musubi

# Mount config.yaml read-only at /etc/musubi/config.yaml, and a volume at /data
# for the database (database.path: /data/connector.db) and its downloads/ cache.
ENTRYPOINT ["/usr/local/bin/suwayomi-musubi", "-config", "/etc/musubi/config.yaml"]

EXPOSE 8080

# The OAuth metadata endpoint needs no token, so it makes a cheap health check.
# This assumes server.port is 8080.
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD wget -q -O /dev/null http://127.0.0.1:8080/.well-known/oauth-authorization-server
