FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/ha-read-cache/ cmd/ha-read-cache/
COPY internal/hareadcache/ internal/hareadcache/
RUN CGO_ENABLED=0 GOOS=linux go build -mod=readonly -trimpath -o /out/ha-read-cache ./cmd/ha-read-cache

FROM alpine:3.22
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/ha-read-cache /usr/local/bin/ha-read-cache
USER 10001:10001
HEALTHCHECK --interval=5s --timeout=3s --start-period=5s --retries=3 \
  CMD wget -q -T 2 -O /dev/null http://127.0.0.1:9902/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/ha-read-cache"]
