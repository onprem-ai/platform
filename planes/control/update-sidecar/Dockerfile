# The control plane's update-sidecar (update_sidecar.py): standard library
# only, so nothing is resolved at build time.
FROM python:3.12-alpine@sha256:1b668429b3511ab407d8e00648891631b0b1a4d7e15e3ca70f38ab5b91ad4ab4
# The operating system packages: Alpine 3.24, the base image's release, pinned by the
# base image's digest and, for every package this image upgrades or adds, by its exact
# version. Alpine keeps only the current build of each package, so a pinned version that
# is replaced fails the build loudly instead of installing something else; moving a
# version is a deliberate change, like a lockfile update, at least 72 hours after the
# package was built (SECURITY.md, supply-chain policy). The base image's own pip, which
# nothing in the image runs, is removed, and with it ensurepip. The control plane's three
# Python images use one base digest and one version of each shared package
# (test_python_base_images.py).
# zlib 1.4-r0 (CVE-2026-27171; Alpine's "security upgrade to 1.4", built 2026-11-06)
# was taken inside the 72 hours under the security exception, approved on 2026-11-06:
# Alpine's index no longer holds 1.3.2-r1, so the image did not build.
ARG ZLIB_VERSION=1.4-r0
# musl 1.2.6-r3 (arbitrary code execution through an integer overflow in regcomp, HIGH):
# the release image scan found the base image's 1.2.6-r2; built 2026-10-21, outside the
# 72-hour window.
# krb5-libs 1.22.4-r0 (HIGH: a KDC denial of service through stack exhaustion, found by
# the release image scan against 1.22.3-r0). Alpine built the fix on 2026-12-15, inside
# the 7 days: taken under the security exception (SECURITY.md), on the human's
# instruction of 2026-12-17 to fix the scan's findings and release; the person who
# merges reads the advisory and the fix diff and says so in the merge.
ARG KRB5_VERSION=1.22.4-r0
ARG TZDATA_VERSION=2026f-r0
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
        "krb5-libs=${KRB5_VERSION}" "sqlite-libs=${SQLITE_VERSION}" \
    && python -m pip uninstall --yes --quiet pip \
    && rm -rf /usr/local/lib/python3.12/ensurepip
COPY update_sidecar.py /app/update_sidecar.py
# Modes set explicitly, the same on every builder, whatever the build context's.
RUN chmod 755 /app && chmod 644 /app/update_sidecar.py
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
USER 65534:65534
EXPOSE 8460
HEALTHCHECK --interval=10s --timeout=3s --retries=6 CMD ["python", "-c", "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8460/health', timeout=2)"]
CMD ["python", "/app/update_sidecar.py"]
