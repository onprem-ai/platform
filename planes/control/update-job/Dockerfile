# The control plane's update job: onprem-ai-ctl, the control plane's program, with
# the docker CLI and its compose plugin. It runs `onprem-ai-ctl update-job`, the
# same update `onprem-ai-ctl update` runs on the machine
# (planes/control/ctl/internal/controlplane/update.go). The container-admission-control starts
# it by digest, with the request in its environment and the install directory
# mounted at its own path; it is never a compose service.
#
# Built from the repository root: the program is the module planes/control/ctl,
# cross-compiled on the build machine's own architecture for the image's. The docker
# CLI and its compose plugin are built from source (below). All three are statically
# linked, so the image has no shell and no package
# manager beside the one program that runs.
# Every image is pinned by digest and published for linux/amd64 and linux/arm64.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
ARG TARGETOS
ARG TARGETARCH
# The one module of the repository it imports is the container admission
# control (a replace directive, no download): its reader of the machine's
# trusted-certificate-authorities folder, which every Go reader of the folder
# shares, its checks of the container engine's proxy and trust store, and its
# SELinux label rules.
COPY planes/inference/container-admission-control/go.mod /src/planes/inference/container-admission-control/go.mod
COPY planes/inference/container-admission-control/enginesetup/ /src/planes/inference/container-admission-control/enginesetup/
COPY planes/inference/container-admission-control/trustedauthorities/ /src/planes/inference/container-admission-control/trustedauthorities/
COPY planes/inference/container-admission-control/selinuxrules/ /src/planes/inference/container-admission-control/selinuxrules/
WORKDIR /src/planes/control/ctl
COPY planes/control/ctl/go.mod planes/control/ctl/go.sum ./
RUN go mod download && go mod verify
COPY planes/control/ctl/ ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /onprem-ai-ctl ./cmd/onprem-ai-ctl

# The compose plugin: Docker Compose v5.6.0, the latest release, built here from its
# source at the tag's commit, as its own release build does (Makefile: -trimpath, the
# e2e build tag, the version in internal.Version, CGO off), with these differences: Go
# 1.27.5 instead of 1.26.8, and golang.org/x/net 0.64.0 instead of 0.58.0 (with the
# x/crypto 0.60.0, x/sys 0.50.0, x/term 0.48.0 and x/text 0.44.0 it requires; the release
# image scan found two HIGH findings against 0.62.0). The release binary carries Go
# 1.26.8's and x/net 0.58.0's known vulnerabilities (CVE-2026-78667, CVE-2026-78669,
# CVE-2026-97031, and 13 medium) and no compose release has the fix yet. It also takes
# github.com/containerd/containerd/v2 v2.4.2 instead of v2.4.1 (a HIGH finding of the
# release image scan: a daemon crash through a malformed digest in a subject-annotated
# descriptor; v2.4.2 of 2026-10-13, outside the 7-day window), and
# github.com/klauspost/compress v1.20.2 instead of v1.20.0 (CVE-2026-116591, a denial of
# service through a crafted zstd frame, HIGH, a finding of the image scan; v1.20.2 of
# 2026-10-12, outside the 7-day window). The source is
# fetched by its commit, and every module is verified against go.sum. Return to the
# release binary, and remove this stage, when a compose release carries the fix.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS compose
ARG TARGETOS
ARG TARGETARCH
ARG COMPOSE_VERSION=v5.6.0
ARG COMPOSE_COMMIT=42f48072bbf92ee9b0e43f9fdf2008d03546e7ca
ARG COMPOSE_SOURCE_SHA256=ad5c45235d360b43c7ad630dc9257ff2f3b1419b9cae26c1572bb801642173c6
WORKDIR /src/compose
RUN wget -q -O /tmp/compose.tar.gz "https://github.com/docker/compose/archive/${COMPOSE_COMMIT}.tar.gz" \
    && echo "${COMPOSE_SOURCE_SHA256}  /tmp/compose.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/compose.tar.gz --strip-components=1 \
    && rm /tmp/compose.tar.gz \
    && go get golang.org/x/net@v0.64.0 github.com/containerd/containerd/v2@v2.4.2 \
        github.com/klauspost/compress@v1.20.2 \
    && go mod download && go mod verify \
    && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -tags e2e \
        -ldflags "-w -X github.com/docker/compose/v5/internal.Version=${COMPOSE_VERSION}" \
        -o /docker-compose ./cmd

# The docker CLI: Docker CLI v29.9.2, built here from its source at the tag's commit,
# as its own release build does (scripts/build/binary: the version and commit in
# cli/version, the grpcnotrace tag, its vendor.mod as the module file), statically
# with CGO off, with these differences: Go 1.27.5 instead of 1.26.10 (the release image
# scan found CVE-2026-97054, net/http's MaxBytesReader, HIGH, in the docker:29.9.2-cli
# binary), github.com/go-jose/go-jose/v4 v4.1.6 instead of v4.1.5 (CVE-2026-116587, a
# denial of service through crafted RSA parameters in JWKs, HIGH), golang.org/x/net
# 0.64.0 instead of 0.60.0 (CVE-2026-78661, golang.org/x/net/html, and two HIGH findings
# of the release image scan against 0.62.0), and
# github.com/klauspost/compress v1.20.2 instead of v1.20.1 (CVE-2026-116591, a denial of
# service through a crafted zstd frame, HIGH, a finding of the image scan; v1.20.2 of
# 2026-10-12, outside the 7-day window). The source is fetched
# by its commit, and every module is verified against go.sum.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS docker-cli
ARG TARGETOS
ARG TARGETARCH
ARG DOCKER_CLI_VERSION=29.9.2
ARG DOCKER_CLI_COMMIT=0cc0fc64632a9ee9cab5884b99fee3b43f08a3e2
ARG DOCKER_CLI_SOURCE_SHA256=87dfe4db950d39ae1ca73fff80073a126f887bdd3d4998b58c7864bbf97356fa
WORKDIR /src/cli
RUN wget -q -O /tmp/cli.tar.gz "https://github.com/docker/cli/archive/${DOCKER_CLI_COMMIT}.tar.gz" \
    && echo "${DOCKER_CLI_SOURCE_SHA256}  /tmp/cli.tar.gz" | sha256sum -c - \
    && tar -xzf /tmp/cli.tar.gz --strip-components=1 \
    && rm /tmp/cli.tar.gz \
    && ln -s vendor.mod go.mod && ln -s vendor.sum go.sum \
    && go get github.com/go-jose/go-jose/v4@v4.1.6 golang.org/x/net@v0.64.0 \
        github.com/klauspost/compress@v1.20.2 \
    && go mod download && go mod verify \
    && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -mod=mod -trimpath -tags grpcnotrace \
        -ldflags "-w -X github.com/docker/cli/cli/version.GitCommit=${DOCKER_CLI_COMMIT} -X github.com/docker/cli/cli/version.Version=${DOCKER_CLI_VERSION}" \
        -o /docker ./cmd/docker

FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
COPY --from=docker-cli /docker /usr/local/bin/docker
COPY --from=compose /docker-compose /usr/local/libexec/docker/cli-plugins/docker-compose
COPY --from=build /onprem-ai-ctl /usr/local/bin/onprem-ai-ctl
ENV PATH=/usr/local/bin
ENTRYPOINT ["/usr/local/bin/onprem-ai-ctl", "update-job"]
