# Multi-stage build for Vue frontend
# Stage 1: Build the Vue app. The bundle is the same on every architecture, so
# it is built on the build machine's own ($BUILDPLATFORM) and copied into each
# architecture's nginx image, never built again under emulation.
FROM --platform=$BUILDPLATFORM node:24.21.0-slim@sha256:d6aa754f16b3197301076f047b5def2f02ea1dbbc2ca920407d46d7ec7f87b20 AS builder

WORKDIR /workspace/frontend

# Copy package files first for better caching
COPY package*.json ./

# Install dependencies
RUN npm ci

# Copy source code
COPY . .

# Build for production. The bundle's modes are set here, so the nginx stage
# copies files that already carry them: nginx's workers run unprivileged and
# must read them, whatever the modes in the build context. The build with its
# source maps needs more than 2 GB of heap (it aborts at 2048 MB), and Node's
# default heap follows the build machine's memory, so a smaller machine (a
# GitHub runner) aborted where a larger one passed: the heap is set here.
ENV NODE_OPTIONS=--max-old-space-size=4096
RUN npm run build \
    && find dist -type d -exec chmod 755 {} + \
    && find dist -type f -exec chmod 644 {} +

# Stage 2: the edge proxy. nginx on Alpine 3.24 (OpenSSL 3.5), pinned by digest:
# the hybrid post-quantum key exchange edge/nginx.conf names (X25519MLKEM768)
# needs OpenSSL 3.5 or newer, and nginx refuses to start on an older one. The
# gate edge/test-edge.sh checks the OpenSSL of exactly this image. nginx 1.30.7
# (nginx.org's build 1.30.7-r1; the release image scan found four CRITICAL and two HIGH
# findings in 1.30.6-r1: use-after-free conditions in the HTTP/2, HTTP/3, mail proxy and
# resolver code, an HTTP/2 flow control window overflow, a denial of service through a
# crafted TLS connection) was taken inside the 7 days under the security exception, on
# the image of 2026-11-20, approved on 2026-11-21.
FROM nginx:1.30.7-alpine@sha256:caf4e1e032a20f9c3c5e28fc7f25ffd768ad8677b4975c54193075997b3a97e3

# The operating system packages the base image carries an older build of, upgraded to
# an exact version. Alpine keeps only the current build of each package, so a pinned
# version that is replaced fails the build instead of installing something else; moving
# one is a deliberate change, at least 72 hours after the package was built (SECURITY.md,
# supply-chain policy). libexpat 2.9.0-r0 (CVE-2026-102633, CVE-2026-77214) was taken
# inside the 72 hours under the security exception, approved on 2026-10-17. The same
# versions as the control plane's Python images (test_python_base_images.py).
# libx11 1.8.14-r0 (heap-based buffer overflow via a malicious X server, HIGH) was taken
# inside the 72 hours under the security exception, approved on 2026-10-18.
# brotli-libs 1.2.1-r0 (CVE-2026-111497, an out-of-bounds write in the decoder,
# CRITICAL) and curl and libcurl 8.23.0-r0 (CVE-2026-92392, an HTTP/2 upload
# use-after-free, HIGH): the release image scan found the base image's older builds,
# approved on 2026-10-30; the same versions the backend image takes, outside the
# 72-hour window.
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
# libxslt 1.1.43-r4 (two HIGH findings of the release image scan against 1.1.43-r3: a
# type confusion and a use after free in XML; Alpine's build of 2026-11-10) was taken
# inside the 72 hours under the security exception, approved on 2026-11-10.
# libxml2 2.13.9-r3 (CVE-2026-86144, information disclosure, SSRF or a denial of service
# through improper parseFlags propagation, HIGH; the release image scan found the base
# image's 2.13.9-r2; Alpine's build of 2026-11-20) was taken inside the 72 hours under
# the security exception, approved on 2026-11-21.
# libexpat 2.11.0-r0 was taken under the standing override of 2026-11-25 (#401):
# Alpine's index no longer holds 2.10.0-r0.
# libxml2 2.13.9-r5 was taken under the same standing override: Alpine's index no
# longer holds 2.13.9-r3 (taken on 2026-11-21 for CVE-2026-86144, see above).
ARG LIBEXPAT_VERSION=2.11.0-r0
ARG LIBX11_VERSION=1.8.14-r0
ARG LIBXSLT_VERSION=1.1.43-r4
ARG LIBXML2_VERSION=2.13.9-r5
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
# Alpine's arm64 index does not serve busybox 1.37.0-r34 yet (checked 2026-12-17, a day
# after its x86_64 build), so one pin cannot build both architectures. The arm64 image
# takes 1.37.0-r32, the build Alpine serves for it, until arm64 serves the fix; its
# finding is accepted in .trivyignore.yaml for arm64 only, with an expiry date. When
# dev/alpine-pins.sh on arm64 names it, this ARG, the selection below and that entry go.
ARG TARGETARCH
ARG BUSYBOX_VERSION_ARM64=1.37.0-r32
RUN if [ "$TARGETARCH" = arm64 ]; then BUSYBOX_VERSION="$BUSYBOX_VERSION_ARM64"; fi \
    && apk add --no-cache "busybox=${BUSYBOX_VERSION}" "busybox-binsh=${BUSYBOX_VERSION}" \
        "ssl_client=${BUSYBOX_VERSION}" "libcrypto3=${OPENSSL_VERSION}" "libssl3=${OPENSSL_VERSION}" \
        "zlib=${ZLIB_VERSION}" musl=1.2.6-r3 musl-utils=1.2.6-r3 "libexpat=${LIBEXPAT_VERSION}" \
        "libx11=${LIBX11_VERSION}" brotli-libs=1.2.1-r0 curl=8.23.0-r0 libcurl=8.23.0-r0 \
        "libxslt=${LIBXSLT_VERSION}" "libxml2=${LIBXML2_VERSION}"

# The edge's configuration: the routing every deployment shares, and production's
# answer for the control plane port's `/` (the built UI). The development stack
# mounts the same nginx.conf with the Vite dev server's answer instead.
COPY edge/nginx.conf /etc/nginx/nginx.conf
COPY edge/control-plane-ui.production.conf /etc/nginx/edge/control-plane-ui.conf
COPY edge/edge-entrypoint.sh edge/edge-reload.sh edge/edge-healthcheck.sh /usr/local/bin/

# Copy built assets from builder stage
COPY --from=builder /workspace/frontend/dist /usr/share/nginx/html

# The configuration's modes, whatever the build context's.
RUN chmod 644 /etc/nginx/nginx.conf /etc/nginx/edge/control-plane-ui.conf \
    && chmod 755 /usr/local/bin/edge-entrypoint.sh /usr/local/bin/edge-reload.sh \
    && chown 1000:1000 /var/cache/nginx

# Not root: uid 1000, the certificate writer's, so nginx reads the keys it
# writes with mode 0600. nginx's temporary files (compiled to /var/cache/nginx)
# are this user's; the rendered listeners and the pid file are under /tmp. The
# compose file lets this container's network namespace bind 443 and 3443
# without a capability.
USER 1000:1000

# 443: the inference port. 3443: the control plane port.
EXPOSE 443 3443

# nginx in the foreground, reloaded whenever the certificate writer delivers new
# certificates or new revocations. The entrypoint first renders each port's
# listener from TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT and
# TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT (both empty by default).
ENTRYPOINT ["/usr/local/bin/edge-entrypoint.sh"]
