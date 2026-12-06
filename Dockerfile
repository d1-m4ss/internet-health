# Internet Health: monitoring with a web page, Speedtest (Fast.com, Cloudflare, Ookla) and Telegram alerts.
# It started as a fork of NetProbe_Python (MIT, see THIRD_PARTY_NOTICES.md). Since 2.0.0 it is one static Go binary in an
# image made FROM scratch: the same environment variables, the same /data folder, the same port as the Python image.
FROM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build
RUN apk add --no-cache ca-certificates
WORKDIR /src
COPY go/go.mod go/go.sum ./
RUN go mod download
COPY go/ ./
# the page is embedded: the file the Python image used to ship is the one that goes in
COPY src/index.html internal/web/index.html
ARG VERSION=dev
ARG TARGETARCH
RUN CGO_ENABLED=0 GOARCH=${TARGETARCH:-amd64} go build -trimpath -ldflags="-s -w" -o /out/internet-health ./cmd/internet-health \
 && mkdir -p /out/tmp && chmod 1777 /out/tmp

FROM scratch
# CA certificates (Fast.com, IP lookups, Telegram, the Ookla CLI download); /tmp is the HOME of the Ookla CLI
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /out/tmp /tmp
COPY --from=build /out/internet-health /internet-health

ENV HOME=/tmp \
    SSL_CERT_FILE=/etc/ssl/certs/ca-certificates.crt \
    WEB_PORT=8080

ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.title="Internet Health" \
      org.opencontainers.image.description="Home internet monitoring: per-target history, readable outage alerts (Telegram, Unraid), packet-loss report, WAN / ISP, Speedtest (Fast.com, Cloudflare, Ookla)" \
      org.opencontainers.image.source="https://github.com/d1-m4ss/internet-health" \
      org.opencontainers.image.licenses="MIT" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      net.unraid.docker.icon="https://raw.githubusercontent.com/d1-m4ss/internet-health/main/docs/icon.png"

# /api/health answers 503 when the probe loop has stored no cycle for a long time (the web page alone being up is not enough)
HEALTHCHECK --interval=60s --timeout=8s --start-period=90s --retries=3 \
  CMD ["/internet-health", "healthcheck"]

# starts as root only to hand /data to PUID:PGID (default 99:100), then runs the server as that user
ENTRYPOINT ["/internet-health"]
CMD ["serve"]
