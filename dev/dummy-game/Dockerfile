FROM golang:1.26-alpine AS builder

WORKDIR /src
COPY go.mod ./
COPY dev/dummy-game ./dev/dummy-game

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/dummy-game ./dev/dummy-game

FROM alpine:3.21

RUN adduser -D -u 1000 realmkeep && mkdir -p /data && chown -R 1000:1000 /data

COPY --from=builder /out/dummy-game /usr/local/bin/dummy-game

USER 1000:1000
WORKDIR /data
VOLUME ["/data"]
EXPOSE 8212

HEALTHCHECK --interval=5s --timeout=2s --start-period=2s --retries=3 \
  CMD ["/usr/local/bin/dummy-game", "--healthcheck"]

ENTRYPOINT ["/usr/local/bin/dummy-game"]
