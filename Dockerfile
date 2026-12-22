# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27.4-bookworm@sha256:ce59b41415e2524ae99926fe1f37ce48ba8c194dcbd2a56a65436cdcefa2bd34 AS build
WORKDIR /src
COPY go.mod go.sum ./
ENV GOTOOLCHAIN=local
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY LICENSE ./
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build <<'SH'
set -eu
for arch in amd64 arm64; do
    dir="/rootfs/opt/agent-assets/$arch"
    mkdir -p "$dir"
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build \
        -trimpath -ldflags="-s -w -X main.version=$VERSION" -o "$dir/sing-box-monitor" ./cmd/monitor
    (cd "$dir" && sha256sum sing-box-monitor > sing-box-monitor.sha256)
done
SH

ARG TARGETARCH
RUN install -d -m 0700 -o 65532 -g 65532 /rootfs/data \
    && install -d -m 1777 /rootfs/tmp \
    && install -d /rootfs/usr/local/bin \
    && ln -s "/opt/agent-assets/$TARGETARCH/sing-box-monitor" /rootfs/usr/local/bin/sing-box-monitor \
    && install -D -m 0644 /src/LICENSE /rootfs/usr/share/licenses/sing-box-monitor/LICENSE \
    && install -D -m 0644 /src/internal/singbox/proto/NOTICE /rootfs/usr/share/licenses/sing-box-monitor/SAGER-NOTICE \
    && install -D -m 0644 /etc/ssl/certs/ca-certificates.crt /rootfs/etc/ssl/certs/ca-certificates.crt

FROM scratch
LABEL org.opencontainers.image.source="https://github.com/haoqianwei/sing-box-monitor"
COPY --from=build /rootfs/ /
USER 65532:65532
ENV MONITOR_LISTEN=:8080 \
    MONITOR_DATA_DIR=/data \
    MONITOR_ASSET_DIR=/opt/agent-assets
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/sing-box-monitor"]
CMD ["hub"]
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/usr/local/bin/sing-box-monitor", "healthcheck"]
