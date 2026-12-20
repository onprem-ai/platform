# The control plane's production image. The compose file runs it twice: once
# as the init step (`python -m control_plane.initialize`: the database
# migrations, once, before anything else starts; issue #19) and once as the
# control plane itself (the CMD below). One image, so the migrations the init
# step applies are always the ones the control plane was built with.
#
# Built from the repository root (release/control-plane-images.txt), because its
# sources are in two places: the backend's own folder and the user-facing
# documentation in docs/. Dockerfile.dockerignore, beside this file, names the only
# paths the build may see.
#
# Two stages: the build stage installs the dependencies from the lock with uv
# and gathers the sources; the runtime stage receives only the finished
# environment and the sources. No package cache, no uv, and no second copy of
# the environment reach the image. The files belong to root and are readable --
# never writable -- by the control plane's user: it writes nothing of its own
# (its scratch space is the system temporary directory), and it cannot change
# its own code.

# Alertmanager's amtool checks an alert notification configuration before the control
# plane stores it (control_plane/alert_notifications.py). Built here from the source of
# the release the deployment runs Alertmanager from (v0.34.2, deploy/compose.template.yaml),
# at the tag's commit, so the check and the service that loads the configuration are
# one release, as its own release build does (netgo, the version in
# prometheus/common/version, CGO off), with three differences: Go 1.27.5 instead of
# 1.26.10 (CVE-2026-97054, net/http's MaxBytesReader, HIGH), golang.org/x/net 0.64.0
# instead of 0.60.0 (CVE-2026-78661, golang.org/x/net/html, and two HIGH findings of the
# release image scan against 0.62.0: a malicious backend's flood of trailers, and
# unbounded Unicode hostname conversion; v0.64.0 of 2026-12-08), and
# github.com/klauspost/compress v1.20.2 instead of v1.19.1 (CVE-2026-116591, a denial of
# service through a crafted zstd frame, HIGH, a finding of the image scan; v1.20.2 of
# 2026-10-12, outside the 7-day window). The source is fetched by its
# commit, and every module is verified against go.sum.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS alertmanager
ARG TARGETOS
ARG TARGETARCH
ARG ALERTMANAGER_VERSION=0.34.2
ARG ALERTMANAGER_COMMIT=828ea7d5a1b84ea3b41733c2a50d03a3b38d8257
ARG ALERTMANAGER_SOURCE_SHA256=d62a89cf46fdd7b60a51644f4b2cd03deff460b99baae6b7bbc8586040039825
WORKDIR /src/alertmanager
RUN wget -q -O /tmp/alertmanager.tar.gz "https://github.com/prometheus/alertmanager/archive/${ALERTMANAGER_COMMIT}.tar.gz" \
    && echo "${ALERTMANAGER_SOURCE_SHA256}  /tmp/alertmanager.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/alertmanager.tar.gz --strip-components=1 \
    && rm /tmp/alertmanager.tar.gz \
    && go get golang.org/x/net@v0.64.0 github.com/klauspost/compress@v1.20.2 \
    && go mod download && go mod verify \
    && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -tags netgo \
        -ldflags "-s -w -X github.com/prometheus/common/version.Version=${ALERTMANAGER_VERSION} -X github.com/prometheus/common/version.Revision=${ALERTMANAGER_COMMIT}" \
        -o /amtool ./cmd/amtool

FROM python:3.12-alpine@sha256:1b668429b3511ab407d8e00648891631b0b1a4d7e15e3ca70f38ab5b91ad4ab4 AS build

COPY --from=ghcr.io/astral-sh/uv:0.11.19@sha256:b46b03ddfcfbf8f547af7e9eaefdf8a39c8cebcba7c98858d3162bd28cf536f6 /uv /bin/

WORKDIR /workspace

# The environment lives at /opt/venv in both stages: the control plane's own
# package is installed editable, pointing at /workspace, and those paths are
# written into the environment, so both stay where the runtime expects them.
ENV UV_PROJECT_ENVIRONMENT=/opt/venv \
    UV_COMPILE_BYTECODE=1 \
    UV_LINK_MODE=copy \
    UV_NO_CACHE=1 \
    UV_PYTHON_DOWNLOADS=never

# Dependencies first, from the lock, so source changes do not reinstall them.
COPY planes/control/backend/pyproject.toml planes/control/backend/uv.lock planes/control/backend/README.md ./
COPY planes/control/backend/control_plane/__init__.py ./control_plane/__init__.py
COPY planes/control/backend/onprem_ai/__init__.py ./onprem_ai/__init__.py
RUN uv sync --frozen --no-dev \
    && find /opt/venv -type d -exec chmod 755 {} + \
    && find /opt/venv -type f -perm /111 -exec chmod 755 {} + \
    && find /opt/venv -type f ! -perm /111 -exec chmod 644 {} +

# The control plane, the protobuf package it shares with the inference nodes,
# the hardware catalog, the agent skill tree it reads, and the migrations the init step
# applies before the control plane starts.
COPY planes/control/backend/pyproject.toml planes/control/backend/README.md planes/control/backend/alembic.ini ./
COPY planes/control/backend/control_plane ./control_plane
COPY planes/control/backend/onprem_ai ./onprem_ai
COPY planes/control/backend/hardware-catalog ./hardware-catalog
COPY planes/control/backend/agent-skills ./agent-skills
COPY planes/control/backend/migrations ./migrations
# The user-facing documentation, by folder name: the three groups the Documentation
# page, the docs API and the agents read (control_plane/docs_content.py,
# PUBLISHED_GROUPS). No other folder of docs/ is copied: architecture, proposals and
# learnings are for the platform's developers, and Dockerfile.dockerignore keeps them
# out of the build altogether (docs/proposals/documentation-layout.md).
COPY docs/guides ./docs/guides
COPY docs/concepts ./docs/concepts
COPY docs/reference ./docs/reference
RUN rm uv.lock \
    && find /workspace -type d -exec chmod 755 {} + \
    && find /workspace -type f -exec chmod 644 {} +

FROM python:3.12-alpine@sha256:1b668429b3511ab407d8e00648891631b0b1a4d7e15e3ca70f38ab5b91ad4ab4

ENV PATH="/opt/venv/bin:$PATH"

# The runtime user. The TLS roots the control plane needs (the entitlement
# server, model storage, object storage, VictoriaMetrics) are the base image's
# ca-certificates plus the operator's own certificate authorities, merged into
# the shared bundle the variables below name.
# The edge-certificates volume: Docker gives a new named volume the owner and
# mode of the directory the image has at its mount point, and with none it is
# root's, which the certificate writer (uid 1000) cannot write: every fresh
# install's writer then failed with "Permission denied" and the control plane
# never became healthy. 0755: the edge proxy and the transport endpoint read it.
#
# The operating system packages: Alpine 3.24, the base image's release, pinned by the
# base image's digest and, for every package this image upgrades or adds, by its exact
# version. Alpine keeps only the current build of each package, so a pinned version that
# is replaced fails the build loudly instead of installing something else; moving a
# version is a deliberate change, like a lockfile update, at least 72 hours after the
# package was built (SECURITY.md, supply-chain policy). The base image's own pip, which
# nothing in the image runs, is removed, and with it ensurepip. The control plane's three
# Python images use one base digest and one version of each shared package
# (test_python_base_images.py).
#
# git: the control plane fetches git model catalogs with the git program, in a child
# process (control_plane/catalog_git.py, docs/proposals/catalogs.md), at an exact
# version, with the libraries it needs. libexpat 2.9.0-r0 (CVE-2026-102633,
# CVE-2026-77214) was taken inside the 72 hours under the security exception, approved
# on 2026-10-17: Alpine's index holds no other build of it beside git 2.54.0-r0.
# c-ares 1.34.9-r0 (GHSA-wpr3-8q3r-4q8c, GHSA-fqh5-3x7m-wp44, GHSA-97vq-4mxv-7vhm:
# memory corruption and a DNS reply from another server being accepted) was taken
# inside the 72 hours under the security exception, approved on 2026-10-21: Alpine's
# index no longer holds 1.34.8-r0. brotli-libs 1.2.1-r0 (CVE-2026-111497, an
# out-of-bounds write that permits remote code execution) the same way, approved on
# 2026-10-22: Alpine's index no longer holds 1.2.0-r1. libcurl 8.23.0-r0 (21 advisories
# against 8.22.0, among them CVE-2026-92392, an HTTP/2 upload use-after-free) was built
# 88 hours before it was taken, outside the 72-hour window, approved on 2026-10-29:
# Alpine's index no longer holds 8.22.0-r0.
# libexpat 2.10.0-r0 (CVE-2026-113351, a denial of service with XML_ParserReset;
# CVE-2026-115506, billion laughs attacks; CVE-2026-117610, a crash on empty parse
# calls; CVE-2026-118370, a signed integer overflow in storeAtts) was built on
# 2026-11-02, inside the 72 hours, and taken under the security exception, approved
# on 2026-11-03: Alpine's index no longer holds 2.9.0-r0.
# zlib 1.4-r0 (CVE-2026-27171; Alpine's "security upgrade to 1.4", built 2026-11-06)
# was taken inside the 72 hours under the security exception, approved on 2026-11-06:
# Alpine's index no longer holds 1.3.2-r1, so the image did not build.
ARG ZLIB_VERSION=1.4-r0
# musl 1.2.6-r3 (arbitrary code execution through an integer overflow in regcomp, HIGH):
# the release image scan found the base image's 1.2.6-r2; built 2026-10-21, outside the
# 72-hour window.
# git and git-init-template 2.54.1-r0 (Alpine's build of 2026-11-10) were taken inside the
# 72 hours under the security exception, approved on 2026-11-10: Alpine's index no
# longer holds 2.54.0-r0, so the image did not build.
# krb5-libs 1.22.4-r0 (HIGH: a KDC denial of service through stack exhaustion, found by
# the release image scan against 1.22.3-r0). Alpine built the fix on 2026-12-15, inside
# the 7 days: taken under the security exception (SECURITY.md), on the human's
# instruction of 2026-12-17 to fix the scan's findings and release; the person who
# merges reads the advisory and the fix diff and says so in the merge.
# zstd-libs 1.6.0-r1 (Alpine's build of 2026-11-24; no advisory names it) was taken
# inside the 7 days under the standing override the human approved on 2026-11-25
# until issue #401 (Debian for the control plane images): Alpine's index no longer
# holds 1.5.7-r2, so the image did not build.
ARG KRB5_VERSION=1.22.4-r0
ARG TZDATA_VERSION=2026f-r0
ARG GIT_VERSION=2.54.1-r0
# libexpat 2.11.0-r0 was taken under the same standing override of 2026-11-25 (#401):
# Alpine's index no longer holds 2.10.0-r0.
ARG LIBEXPAT_VERSION=2.11.0-r0
# busybox, busybox-binsh and ssl_client 1.37.0-r34 and libcrypto3 and libssl3 3.5.10-r0
# (HIGH: information disclosure through busybox's HTTP daemon, and two OpenSSL QUIC
# denial-of-service findings) fix what the image scan found against the base image's
# 1.37.0-r31 and 3.5.9-r0. busybox 1.37.0-r34 is Alpine's build of 2026-12-16, inside
# the 7 days: Alpine's index no longer holds 1.37.0-r32, so the image did not build;
# taken under the security exception (SECURITY.md) on the human's instruction of
# 2026-12-17 to fix the image findings and release. The person who merges reads the
# advisories and the fix diff and says so in the merge.
ARG BUSYBOX_VERSION=1.37.0-r34
ARG OPENSSL_VERSION=3.5.10-r0
# sqlite-libs 3.54.1-r1 (HIGH: arbitrary command execution through the .recover
# command, found by the release image scan against 3.54.1-r0, which itself fixed three
# HIGH findings against the base image's 3.53.4-r0). Alpine built the fix on 2026-12-16,
# inside the 7 days: taken under the security exception (SECURITY.md), on the human's
# instruction of 2026-12-17 to fix the scan's findings and release; the person who
# merges reads the advisory and the fix diff and says so in the merge.
ARG SQLITE_VERSION=3.54.1-r1
# Alpine's arm64 index does not serve busybox 1.37.0-r34 and sqlite-libs 3.54.1-r1 yet
# (checked 2026-12-17, a day after their x86_64 builds), so one pin cannot build both
# architectures. The arm64 image takes busybox 1.37.0-r32 and sqlite-libs 3.54.1-r0, the
# builds Alpine serves for it, until arm64 serves the fixes; their sqlite and busybox
# findings are accepted in .trivyignore.yaml for arm64 only, with an expiry date. When
# dev/alpine-pins.sh on arm64 names the fixes, these two ARGs, the selection below and
# those entries go.
ARG TARGETARCH
ARG BUSYBOX_VERSION_ARM64=1.37.0-r32
ARG SQLITE_VERSION_ARM64=3.54.1-r0
RUN if [ "$TARGETARCH" = arm64 ]; then \
        BUSYBOX_VERSION="$BUSYBOX_VERSION_ARM64" SQLITE_VERSION="$SQLITE_VERSION_ARM64"; fi \
    && apk add --no-cache "busybox=${BUSYBOX_VERSION}" "busybox-binsh=${BUSYBOX_VERSION}" \
        "ssl_client=${BUSYBOX_VERSION}" "libcrypto3=${OPENSSL_VERSION}" "libssl3=${OPENSSL_VERSION}" \
        "zlib=${ZLIB_VERSION}" musl=1.2.6-r3 musl-utils=1.2.6-r3 "tzdata=${TZDATA_VERSION}" \
        "git=${GIT_VERSION}" "git-init-template=${GIT_VERSION}" "libexpat=${LIBEXPAT_VERSION}" \
        brotli-libs=1.2.1-r0 c-ares=1.34.9-r0 libunistring=1.4.2-r0 libidn2=2.3.8-r0 \
        nghttp2-libs=1.70.0-r0 libpsl=0.21.5-r3 zstd-libs=1.6.0-r1 libcurl=8.23.0-r0 \
        pcre2=10.49-r0 "krb5-libs=${KRB5_VERSION}" "sqlite-libs=${SQLITE_VERSION}" \
    && python -m pip uninstall --yes --quiet pip \
    && rm -rf /usr/local/lib/python3.12/ensurepip

RUN adduser -D -H -h /nonexistent -s /sbin/nologin -u 1000 control-plane \
    && mkdir -p /var/lib/onprem-ai/edge-certificates \
    && chown 1000:1000 /var/lib/onprem-ai/edge-certificates \
    && chmod 0755 /var/lib/onprem-ai/edge-certificates

# The modes were set in the build stage (directories and programs 755, every
# other file 644, owned by root): a chmod here would copy every file into a new
# layer. Numeric modes there, because COPY --chmod with a symbolic X is applied
# unevenly by BuildKit versions.
COPY --from=build /opt/venv /opt/venv
COPY --from=build /workspace /workspace
COPY --from=alertmanager --chmod=755 /amtool /usr/local/bin/amtool
WORKDIR /workspace

# Where the documentation reader finds the three folders copied above; it only reads
# them. Set by this image only: it is not an operator's setting. Unset (a checkout,
# the tests), the reader takes the repository's docs/. The control plane refuses to
# start when one of the three folders is not in the folder named here.
ENV BUILT_IN_DOCUMENTATION_DIR=/workspace/docs

# Every TLS client in the container trusts one file: the shared bundle the
# one-shot trusted-certificate-authorities-bundle-writer service publishes
# before this container starts (the base image's roots plus the operator's own
# certificate authorities, issue #350). Image variables, not an entrypoint, so
# docker compose exec and docker compose run read the same trust; the compose
# file mounts the bundle volume read-only at this path.
ENV SSL_CERT_FILE=/var/lib/onprem-ai/trusted-certificate-authorities-bundle/ca-bundle.pem \
    REQUESTS_CA_BUNDLE=/var/lib/onprem-ai/trusted-certificate-authorities-bundle/ca-bundle.pem \
    AWS_CA_BUNDLE=/var/lib/onprem-ai/trusted-certificate-authorities-bundle/ca-bundle.pem \
    GRPC_DEFAULT_SSL_ROOTS_FILE_PATH=/var/lib/onprem-ai/trusted-certificate-authorities-bundle/ca-bundle.pem \
    GIT_SSL_CAINFO=/var/lib/onprem-ai/trusted-certificate-authorities-bundle/ca-bundle.pem \
    CURL_CA_BUNDLE=/var/lib/onprem-ai/trusted-certificate-authorities-bundle/ca-bundle.pem

# Build arguments for version info, last: every release passes new values, and a
# build argument declared earlier would be part of every later step's cache key,
# so each release candidate would install the packages above again instead of
# taking them from the layer cache.
ARG GIT_SHA=unknown
ARG GIT_BRANCH=unknown
ARG GIT_TAG=unknown
ARG BUILD_TIME=unknown
ENV GIT_SHA=$GIT_SHA \
    GIT_BRANCH=$GIT_BRANCH \
    GIT_TAG=$GIT_TAG \
    BUILD_TIME=$BUILD_TIME
USER 1000:1000

# 8437 serves the control plane's HTTP and Socket.IO; 8451 (the management stream, file
# transfer and leaving) and 8453 (joining) are the plaintext gRPC listeners the edge
# proxy forwards inference node calls to.
EXPOSE 8437 8451 8453

# The same entrypoint the development stack runs (control_plane.main combines
# the FastAPI application and Socket.IO under one ASGI handler). Clients reach
# 8437 only through the edge proxy, which records the client's own address in
# X-Forwarded-For; FORWARDED_ALLOW_IPS (set by the compose file to the edge
# proxy's network) is the list of addresses whose X-Forwarded-For is believed.
# Without it uvicorn trusts only 127.0.0.1, and every request would be recorded
# as coming from the edge proxy.
CMD ["uvicorn", "control_plane.main:app", "--host", "0.0.0.0", "--port", "8437"]
