# The control plane's update-sidecar (update_sidecar.py): standard library
# only, so nothing is resolved at build time.
FROM python:3.12-alpine@sha256:1b668429b3511ab407d8e00648891631b0b1a4d7e15e3ca70f38ab5b91ad4ab4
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
RUN apk upgrade --no-cache \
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
