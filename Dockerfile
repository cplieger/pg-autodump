# check=error=true

# PG_VERSION is the PostgreSQL release whose client tools the pg-builder stage
# compiles. Renovate reads new releases from the official postgres image's tags,
# which track the source releases, so a patch, minor or new major arrives as a
# bump of this one line, and scripts/repin-sha.sh recomputes the tarball pin in
# the same commit. Keep the major at or above the newest server major you dump
# (pg_dump refuses a newer server); the smoke test's server image follows it.
# renovate: datasource=docker depName=postgres
ARG PG_VERSION=19.0
# repin: dep=postgres url=https://ftp.postgresql.org/pub/source/v{version}/postgresql-{version}.tar.bz2
ARG PG_SHA256=a89fd70efbad6a08c7dbed8d4872e3af30170d9e5ca9dc7906523be95b4e692d

# renovate: datasource=docker depName=golang
FROM golang:1.27-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS builder

# GOTOOLCHAIN=auto: a dependency bump that requires a newer Go patch downloads
# that toolchain instead of failing the build, which decouples module updates
# from base-image updates. The build stays reproducible because go.mod pins the
# version; `local` (the golang image default) hard-fails such a build.
ENV GOTOOLCHAIN=auto

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY docs/openapi.go docs/openapi.json docs/api-reference.html docs/
# The release pipeline passes the channel tag as BUILD_VERSION; a local build
# reports "dev".
ARG BUILD_VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 \
    go build -trimpath -ldflags="-s -w -X main.version=${BUILD_VERSION}" -o /pg-autodump ./cmd/pg-autodump

COPY LICENSE NOTICE THIRD_PARTY_NOTICES.md ./
COPY scripts/collect-licenses.sh scripts/collect-licenses.sh
RUN --mount=type=cache,target=/go/pkg/mod \
    sh scripts/collect-licenses.sh --name pg-autodump ./cmd/pg-autodump

# ---------------------------------------------------------------------------
# PostgreSQL client build stage -- compiles pg_dump, pg_dumpall, pg_restore,
# psql and libpq from the source release PG_VERSION names, verified fail-closed
# against PG_SHA256. Alpine packages one PostgreSQL major per release branch
# and its name carries the major (postgresql18-client), which no Renovate
# manager can move; a source build follows PG_VERSION instead. Built on the
# same Alpine pin as the runtime base, so the binaries link the musl, OpenSSL
# and compression libraries the base installs. Only the features a network
# dump client uses are enabled: TLS (OpenSSL), the lz4/zstd/gzip dump
# compression methods and readline for psql. ICU, GSSAPI, LDAP, PAM and the
# server-side languages stay off, so their libraries never reach the image.
# Discarded at the end of the build; /pkg, the license text and the SBOM
# fragment are all that reach the runtime image below.
# ---------------------------------------------------------------------------
# renovate: datasource=docker depName=alpine
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS pg-builder

SHELL ["/bin/ash", "-eo", "pipefail", "-c"]

ARG PG_VERSION
ARG PG_SHA256
# bison, flex and perl: release tarballs ship no generated parser or catalog
# headers since PostgreSQL 17, so the build generates them, first and alone
# (generated-headers), because a parallel subdirectory build races them.
RUN apk add --no-cache bison build-base curl flex linux-headers lz4-dev openssl-dev \
      perl readline-dev zlib-dev zstd-dev
WORKDIR /build
RUN curl -fsSL --connect-timeout 10 --max-time 300 --retry 3 --retry-all-errors --retry-delay 5 -o /postgresql.tar.bz2 \
      "https://ftp.postgresql.org/pub/source/v${PG_VERSION}/postgresql-${PG_VERSION}.tar.bz2" \
    && { echo "${PG_SHA256}  /postgresql.tar.bz2" | sha256sum -c - || { \
      echo "PostgreSQL sha256 pin mismatch for ${PG_VERSION}: recompute from https://ftp.postgresql.org/pub/source/v${PG_VERSION}/ and update ARG PG_SHA256" >&2; \
      exit 1; \
    }; } \
    && tar -xjf /postgresql.tar.bz2 --strip-components=1 \
    && rm /postgresql.tar.bz2
RUN ./configure --prefix=/usr/local --with-ssl=openssl --with-lz4 --with-zstd \
      --without-icu --without-gssapi --without-ldap --without-pam \
      --without-perl --without-python --without-tcl --without-libxml \
      --without-llvm \
    && make -j"$(nproc)" -C src/backend generated-headers \
    && make -j"$(nproc)" -C src/interfaces/libpq install-strip DESTDIR=/out \
    && make -j"$(nproc)" -C src/bin/pg_dump install-strip DESTDIR=/out \
    && make -j"$(nproc)" -C src/bin/psql install-strip DESTDIR=/out \
    && mkdir -p /pkg/usr/local/bin /pkg/usr/local/lib \
    && cp -a /out/usr/local/bin/pg_dump /out/usr/local/bin/pg_dumpall \
      /out/usr/local/bin/pg_restore /out/usr/local/bin/psql /pkg/usr/local/bin/ \
    && cp -a /out/usr/local/lib/libpq.so.5* /pkg/usr/local/lib/ \
    && mkdir -p /licenses/postgresql \
    && cp COPYRIGHT /licenses/postgresql/COPYRIGHT \
    && printf 'COPYRIGHT from https://ftp.postgresql.org/pub/source/v%s/postgresql-%s.tar.bz2, version %s\n' \
      "${PG_VERSION}" "${PG_VERSION}" "${PG_VERSION}" > /licenses/postgresql/SOURCE \
    && cat > /postgresql.cdx.json <<EOF
{
  "bomFormat": "CycloneDX",
  "specVersion": "1.5",
  "version": 1,
  "components": [
    {
      "bom-ref": "pkg:generic/postgresql@${PG_VERSION}",
      "type": "application",
      "name": "postgresql",
      "version": "${PG_VERSION}",
      "purl": "pkg:generic/postgresql@${PG_VERSION}?download_url=https://ftp.postgresql.org/pub/source/v${PG_VERSION}/postgresql-${PG_VERSION}.tar.bz2&checksum=sha256:${PG_SHA256}",
      "cpe": "cpe:2.3:a:postgresql:postgresql:${PG_VERSION}:*:*:*:*:*:*:*"
    }
  ]
}
EOF

# Alpine for a libc base (the PostgreSQL client links libpq). pg-autodump is a
# plain network client, so there is no Docker socket or docker CLI bundle.
# renovate: datasource=docker depName=alpine
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS base

# apk upgrade: the pinned base ships some packages (e.g. libssl3) at a stale,
# CVE-affected revision; upgrading floats them forward on each rebuild.
# The runtime libraries the pg-builder binaries link: OpenSSL (libssl3 brings
# libcrypto3), lz4, zstd and readline; zlib and musl are already in the base.
# PKG_REFRESH busts the cache for this layer. Without it BuildKit restores the
# layer verbatim on every rebuild, so the `apk upgrade` below floats nothing
# forward after the first build and the image keeps shipping the packages that
# were current then. The central release/CI/scan builds pass today's UTC date.
# The `echo` is load-bearing: BuildKit keys a RUN on the build args it actually
# CONSUMES, so a merely-declared ARG would change nothing.
#
# tini (PID 1 for clean signal handling and zombie reaping) runs in its default
# child-only forwarding mode (no -g): a docker-stop SIGTERM reaches the daemon,
# never the pg_dump children, so the shutdown drain can finish an in-flight
# dump. The app does not depend on that default: every child it spawns leads its
# own process group (the scheduler library's command runner, which internal/pg
# builds every child with), so even a group-forwarding init cannot TERM a dump
# out-of-band.
ARG PKG_REFRESH=static
RUN echo "OS package refresh: ${PKG_REFRESH}" \
    && apk upgrade --no-cache \
    && apk add --no-cache libssl3 lz4-libs readline tini zstd-libs \
    && addgroup -g 65532 -S pgautodump && adduser -S -G pgautodump -u 65532 pgautodump

# pg_dump, pg_dumpall, pg_restore, psql (/usr/local/bin) and libpq
# (/usr/local/lib), built in the pg-builder stage, with their SBOM fragment.
COPY --from=pg-builder /pkg/ /
COPY --from=pg-builder /postgresql.cdx.json /usr/share/sbom/postgresql.cdx.json

COPY --chmod=755 --from=builder /pg-autodump /usr/local/bin/pg-autodump

COPY --from=builder /out/usr/share/licenses /usr/share/licenses
COPY --from=pg-builder /licenses/postgresql /usr/share/licenses/postgresql

# Unprivileged by default: no Docker socket, no root. The container needs only
# network reach to the databases, a read-only .pgpass, and a writable /dumps.
USER 65532:65532

# Reads a copy of base's package database, so the tools installed here are never
# counted as image packages.
# renovate: datasource=docker depName=alpine
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e AS apk-licenses
RUN apk add --no-cache bzip2 curl lzip spdx-licenses-text tar xz zstd
COPY --from=base /lib/apk/db/installed /image/lib/apk/db/installed
COPY --from=base /etc/alpine-release /image/etc/alpine-release
COPY --from=base /etc/apk/arch /image/etc/apk/arch
COPY scripts/collect-licenses.sh licenses/APK-MANIFEST /tmp/apk-licenses/
RUN sh /tmp/apk-licenses/collect-licenses.sh --apk /image \
        --manifest /tmp/apk-licenses/APK-MANIFEST --out /out/usr/share/licenses

# ---------------------------------------------------------------------------
# Test stage — runs the build-time smoke test (tini and the PostgreSQL client
# tools run, the tools at their pinned version + their embedded SBOM fragment is
# present and version-true).
# A failure here fails the centralized `ci / validate` docker build gate,
# because the final stage below depends on this stage's marker. Runs as the
# runtime user (inherited from base); the marker lands in /tmp because / is
# not writable at UID 65532.
# ---------------------------------------------------------------------------
FROM base AS test
ARG PG_VERSION
COPY tests/ /tmp/tests/
# ${PG_VERSION:?} fails the build if the ARG wiring ever breaks, so the
# smoke test's exact-version assertions can never be skipped in-image.
RUN PG_EXPECTED_VERSION="${PG_VERSION:?}" \
    sh /tmp/tests/smoke.sh \
    && touch /tmp/tests-passed

# ---------------------------------------------------------------------------
# Final stage — the runtime image. Must remain last so the CI build gate
# (which builds the default target) produces it; the marker COPY forces the
# test stage to build and pass first (root-owned, zero-byte, shadowed by any
# tmpfs mounted over /tmp at runtime).
# ---------------------------------------------------------------------------
FROM base AS final
COPY --from=test /tmp/tests-passed /tmp/tests-passed

COPY --from=apk-licenses /out/usr/share/licenses/ /usr/share/licenses/

EXPOSE 9472

# Health via the binary's own probe, which asks GET /healthz on loopback: no
# shell, no curl.
HEALTHCHECK --interval=30s --timeout=5s --retries=3 --start-period=6m \
    CMD ["/usr/local/bin/pg-autodump", "health"]

# Default command is the server; `health` and `trigger` are the other verbs.
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/pg-autodump"]
