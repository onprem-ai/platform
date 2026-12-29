# The control plane's production image. The compose file runs it twice: once
# as the init step (`python -m control_plane.initialize`: the database
# migrations, once, before anything else starts) and once as the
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
# out of the build altogether (docs/README.md).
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
# The operating system packages: Alpine 3.24, the base image's release. The base image
# is pinned by digest, and no package is named with an exact version: Alpine's index
# keeps only the newest build of each package, so an exact version stops installing on
# the day Alpine replaces it, and every build would stop with it. Each build upgrades
# the base image's packages to the builds Alpine serves that day, which is how the
# image takes the fixes that are newer than its base image; the release's image scan
# is the gate on the result (SECURITY.md, supply-chain policy). The base
# image's own pip, which nothing in the image runs, is removed, and with it ensurepip.
# The control plane's three Python images use one base digest
# (test_python_base_images.py).
#
# git: the control plane fetches git model catalogs with the git program, in a child
# process (control_plane/catalog_git.py, docs/architecture/catalogs.md), with the
# libraries Alpine's package names for it.
# The day's date, set by release/build-image.sh: a build layer cache would otherwise
# keep the upgrade below from the day its layer was first built.
ARG ALPINE_PACKAGES_DAY
RUN apk upgrade --no-cache \
    && apk add --no-cache git git-init-template \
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
# certificate authorities). Image variables, not an entrypoint, so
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
