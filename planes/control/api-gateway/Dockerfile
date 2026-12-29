# The API gateway's production image.
#
# Two stages: the build stage installs the dependencies from the lock with uv
# (SECURITY.md: every Python dependency is hash-pinned in uv.lock and installed
# frozen, never resolved at build time) and gathers the sources; the runtime
# stage receives only the finished environment and the sources. No package
# cache, no uv, and no second copy of the environment reach the image. The files
# belong to root and are readable -- never writable -- by the gateway's user,
# which writes nothing of its own.

FROM python:3.12-alpine@sha256:1b668429b3511ab407d8e00648891631b0b1a4d7e15e3ca70f38ab5b91ad4ab4 AS build

COPY --from=ghcr.io/astral-sh/uv:0.11.19@sha256:b46b03ddfcfbf8f547af7e9eaefdf8a39c8cebcba7c98858d3162bd28cf536f6 /uv /bin/

WORKDIR /workspace

ENV UV_PROJECT_ENVIRONMENT=/opt/venv \
    UV_COMPILE_BYTECODE=1 \
    UV_LINK_MODE=copy \
    UV_NO_CACHE=1 \
    UV_PYTHON_DOWNLOADS=never

# --no-install-project: the gateway runs from the source tree in /workspace, not
# as an installed package.
COPY pyproject.toml uv.lock README.md ./
RUN uv sync --frozen --no-dev --no-install-project \
    && find /opt/venv -type d -exec chmod 755 {} + \
    && find /opt/venv -type f -perm /111 -exec chmod 755 {} + \
    && find /opt/venv -type f ! -perm /111 -exec chmod 644 {} +

COPY api_gateway ./api_gateway
COPY onprem_ai ./onprem_ai
# The Envoy external processing bindings the gateway speaks to the endpoint picker with
# (generated from contracts/vendored/envoy-ext-proc).
COPY envoy ./envoy
COPY udpa ./udpa
COPY validate ./validate
COPY xds ./xds
RUN rm pyproject.toml uv.lock README.md \
    && find /workspace -type d -exec chmod 755 {} + \
    && find /workspace -type f -exec chmod 644 {} +

# The llm-d router's endpoint picker, which chooses each request's replica: llm-d
# v1.0.0 (published 2026-10-16), built here from its source at the tag's commit, as its
# own image build does (Dockerfile.epp: a static Go executable, CGO off, the commit and
# the ref in its version package), with two differences: Go 1.27.5 instead of 1.27.2
# (CVE-2026-97054, net/http's MaxBytesReader, HIGH; CVE-2026-111943, crypto/x509), and
# golang.org/x/net 0.64.0 instead of 0.60.0 (CVE-2026-78661, golang.org/x/net/html, and
# two HIGH findings of the release image scan against 0.62.0: a malicious backend's
# flood of trailers, and unbounded Unicode hostname conversion; v0.64.0 of 2026-12-08).
# The gateway runs it as a child process (api_gateway/endpoint_picker.py); its ports are not
# published. The source is fetched by its commit, and every module is verified against
# go.sum. Return to the upstream image when an llm-d release carries the fixes.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS endpoint-picker
ARG TARGETOS
ARG TARGETARCH
ARG LLM_D_REF=v1.0.0
ARG LLM_D_COMMIT=b9393d1a9f1d5a72ecd86f8d2b643ab54c2a9b92
ARG LLM_D_SOURCE_SHA256=d696656f5079e504345a5bd761a027b20b0804336787805e308022fc231621af
WORKDIR /src/llm-d
RUN wget -q -O /tmp/llm-d.tar.gz "https://github.com/llm-d/llm-d-inference-scheduler/archive/${LLM_D_COMMIT}.tar.gz" \
    && echo "${LLM_D_SOURCE_SHA256}  /tmp/llm-d.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/llm-d.tar.gz --strip-components=1 \
    && rm /tmp/llm-d.tar.gz \
    && go get golang.org/x/net@v0.64.0 \
    && go mod download && go mod verify \
    && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
        -ldflags "-s -w -X github.com/llm-d/llm-d-router/version.CommitSHA=${LLM_D_COMMIT} -X github.com/llm-d/llm-d-router/version.BuildRef=${LLM_D_REF}" \
        -o /epp ./cmd/epp

FROM python:3.12-alpine@sha256:1b668429b3511ab407d8e00648891631b0b1a4d7e15e3ca70f38ab5b91ad4ab4

ENV PATH="/opt/venv/bin:$PATH"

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
# The day's date, set by release/build-image.sh: a build layer cache would otherwise
# keep the upgrade below from the day its layer was first built.
ARG ALPINE_PACKAGES_DAY
RUN apk upgrade --no-cache \
    && python -m pip uninstall --yes --quiet pip \
    && rm -rf /usr/local/lib/python3.12/ensurepip

COPY --from=endpoint-picker --chmod=755 /epp /opt/llm-d/epp

# The gateway's user. It writes nothing of its own -- no volume, no key, no certificate --
# beyond the endpoint picker's configuration and endpoints file in /tmp, the container's
# own scratch space, rewritten at every start.
RUN adduser -D -H -h /nonexistent -s /sbin/nologin -u 1000 api-gateway

# The modes were set in the build stage (directories and programs 755, every
# other file 644, owned by root): a chmod here would copy every file into a new
# layer. Numeric modes there, because COPY --chmod with a symbolic X is applied
# unevenly by BuildKit versions.
COPY --from=build /opt/venv /opt/venv
COPY --from=build /workspace /workspace
WORKDIR /workspace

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
USER 1000:1000

# 8450 serves the OpenAI-compatible HTTP API; 8452 is the inference API tunnel's
# plaintext gRPC listener, which the control plane's edge proxy forwards the inference
# nodes' tunnels to after it ended their TLS connection. Neither is published.
EXPOSE 8450 8452

CMD ["python", "-m", "api_gateway", "--host", "0.0.0.0", "--port", "8450"]
