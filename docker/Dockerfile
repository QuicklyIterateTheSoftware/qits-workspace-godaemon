# qits-workspace-godaemon: the Go agent daemon of the workspace containers (qits-4214).
#
# Build from the repository root:
#
#     docker build -f docker/Dockerfile --build-arg QITS_DOMAIN=<domain> \
#       --secret id=qits-client-id,src=<file> --secret id=qits-client-secret,src=<file> .

ARG QITS_DOMAIN=wohlben.eu
ARG WORKSPACE_BASE=registry.qits.${QITS_DOMAIN}/qits/workspace-base:2026.1231.162629

# --- build: static Go binary (no CGO required for the daemon itself) --------------------------
FROM registry.qits.${QITS_DOMAIN}/hub/library/golang:1.27 AS build
ARG QITS_DOMAIN
ARG GOPROXY
ARG GONOSUMDB
ARG QITS_VERSION=dev
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    --mount=type=secret,id=qits-client-id \
    --mount=type=secret,id=qits-client-secret \
    set -eu; \
    GOPROXY="${GOPROXY:-https://registry.qits.$QITS_DOMAIN/artifacts/go/go,https://registry.qits.$QITS_DOMAIN/artifacts/go/golang,off}"; \
    GONOSUMDB="${GONOSUMDB:-qits.$QITS_DOMAIN}"; \
    export GOPROXY GONOSUMDB; \
    id="$(cat /run/secrets/qits-client-id 2>/dev/null || true)"; \
    secret="$(cat /run/secrets/qits-client-secret 2>/dev/null || true)"; \
    if [ -n "$secret" ]; then \
      NETRC=/tmp/qits-netrc; export NETRC; \
      (umask 077; printf 'machine registry.qits.%s login %s password %s\n' \
        "$QITS_DOMAIN" "$id" "$secret" > "$NETRC"); \
    fi; \
    status=0; \
    go mod download || status=$?; \
    rm -f /tmp/qits-netrc; \
    [ "$status" = 0 ] || exit "$status"; \
    BUILD_TIME="$(date -u +%Y-%m-%dT%H:%M:%SZ)" \
 && GOPROXY=off go build -trimpath \
    -ldflags "-s -w -X qits.wohlben.eu/qits-workspace-godaemon/internal/buildinfo.Version=${QITS_VERSION} -X qits.wohlben.eu/qits-workspace-godaemon/internal/buildinfo.BuildTime=${BUILD_TIME}" \
    -o /out/qits-workspace-daemon ./cmd/qits-workspace-daemon

# --- runtime: workspace toolchain with the unified daemon as entrypoint -----------------------
FROM ${WORKSPACE_BASE}

COPY --from=build /out/qits-workspace-daemon /usr/local/bin/qits-workspace-daemon
RUN chmod +x /usr/local/bin/qits-workspace-daemon \
 && ln -sf /usr/local/bin/qits-workspace-daemon /usr/local/bin/qits-with-telemetry \
 && ln -sf /usr/local/bin/qits-workspace-daemon /usr/local/bin/qits-edit-check \
 && ln -sf /usr/local/bin/qits-workspace-daemon /usr/local/bin/arecord

# Platform trust anchors (qits-2524): start through qits-trust-init, which writes anchors into
# /etc/ssl/qits before exec'ing the daemon. Fail the build if the base predates it.
RUN test -x /usr/local/bin/qits-trust-init \
 || { echo "the base image has no /usr/local/bin/qits-trust-init: its workspace-base predates qits-2524" >&2; exit 1; }
ENTRYPOINT ["/usr/local/bin/qits-trust-init", "/usr/local/bin/qits-workspace-daemon"]
