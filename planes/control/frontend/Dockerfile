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

# The operating system packages: Alpine 3.24, the base image's release. The base image
# is pinned by digest, and no package is named with an exact version: Alpine's index
# keeps only the newest build of each package, so an exact version stops installing on
# the day Alpine replaces it, and every build would stop with it. Each build upgrades
# the base image's packages to the builds Alpine serves that day, which is how the
# image takes the fixes that are newer than its base image; the release's image scan
# is the gate on the result (SECURITY.md, supply-chain policy).
# The day's date, set by release/build-image.sh: a build layer cache would otherwise
# keep the upgrade below from the day its layer was first built.
ARG ALPINE_PACKAGES_DAY
RUN apk upgrade --no-cache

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

# 443: the API port. 444: the port for inference nodes alone. 3443: the control
# plane port.
EXPOSE 443 444 3443 8080

# nginx in the foreground, reloaded whenever the certificate writer delivers new
# certificates or new revocations. The entrypoint first renders each port's
# listener from API_TRUSTED_PROXY_ADDRESSES and
# ADMIN_TRUSTED_PROXY_ADDRESSES (both empty by default).
ENTRYPOINT ["/usr/local/bin/edge-entrypoint.sh"]
