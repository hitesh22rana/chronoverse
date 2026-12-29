FROM golang:1.27.5-alpine3.25 AS build

RUN apk --no-cache upgrade ca-certificates-bundle && \
    apk --no-cache add "ca-certificates>=20261020-r0"

ARG VERSION
ARG NAME
ARG PRIVATE_KEY_PATH
ARG PUBLIC_KEY_PATH
ARG PKG_PATH="github.com/hitesh22rana/chronoverse/internal/pkg/svc"

WORKDIR /app

COPY go.mod .
COPY go.sum .

RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY ./cmd/${NAME} ./cmd/${NAME}
COPY ./internal ./internal
COPY ./pkg ./pkg

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=linux GOARCH=$(go env GOARCH) go build -trimpath \
    -ldflags "-s -w \
    -X '${PKG_PATH}.version=${VERSION}' \
    -X '${PKG_PATH}.name=${NAME}' \
    -X '${PKG_PATH}.authPrivateKeyPath=${PRIVATE_KEY_PATH}' \
    -X '${PKG_PATH}.authPublicKeyPath=${PUBLIC_KEY_PATH}'" \
    -o /go/bin/service ./cmd/${NAME}

FROM alpine:3.25.1

# Keep this identity stable: Kubernetes fsGroup and Compose Docker-proxy role
# directories grant private-key access only to app UID/GID 100:101.
RUN addgroup -S -g 101 app && adduser -S -D -H -u 100 -G app app

ARG NAME

RUN mkdir -p /certs && \
    chown -R app:app /certs && \
    chmod -R 550 /certs

COPY --from=build --chown=app:app /go/bin/service /bin/service
RUN chmod 500 /bin/service

# tzdata is verified, not just floored: the timezone manifest, the
# wallcron catalog and the dashboard catalog are generated from exactly
# tzdata 2026f
# (scripts/timezone/), so an image silently picking up a newer Alpine
# tzdata would compute occurrences with rules the stored canonical/alias
# names were not generated from. An exact apk pin would instead break
# the build with an unsatisfiable-constraint error as soon as Alpine's
# 3.25 repo supersedes that build (including a same-release -r1
# rebuild, which is harmless here). Keep the floor the alignment test
# parses, accept any 2026f revision, and fail loudly with the
# regeneration step when the IANA release moves.
RUN apk --no-cache upgrade ca-certificates-bundle && \
    apk --no-cache add "ca-certificates>=20261020-r0" "tzdata>=2026f-r0" wget && \
    TZDATA_VERSION=$(awk '/^P:tzdata$/{found=1} found && /^V:/{print substr($0, 3); exit}' /lib/apk/db/installed) && \
    case "${TZDATA_VERSION}" in \
    2026f-r*) ;; \
    *) echo "tzdata ${TZDATA_VERSION:-unknown} does not match the 2026f timezone manifest: regenerate it and the dashboard catalog (scripts/timezone/README.md), then update this check" >&2; exit 1 ;; \
    esac && \
    GRPC_HEALTH_PROBE_VERSION=v0.4.65 && \
    ARCH=$(uname -m) && \
    case ${ARCH} in \
    x86_64) ARCH="amd64" ;; \
    aarch64) ARCH="arm64" ;; \
    *) echo "Unsupported architecture: ${ARCH}" && exit 1 ;; \
    esac && \
    wget -qO/bin/grpc-health-probe https://github.com/grpc-ecosystem/grpc-health-probe/releases/download/${GRPC_HEALTH_PROBE_VERSION}/grpc_health_probe-linux-${ARCH} && \
    chmod +x /bin/grpc-health-probe && \
    apk del wget

USER app

LABEL org.opencontainers.image.source="https://github.com/hitesh22rana/chronoverse"
LABEL org.opencontainers.image.description="Chronoverse ${NAME}"
LABEL org.opencontainers.image.licenses="MIT"

CMD ["/bin/service"]
