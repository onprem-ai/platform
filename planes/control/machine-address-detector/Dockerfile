# The machine address detector, a service of the control plane's compose stack
# (planes/control/ctl/cmd/machine-address-detector): it detects this machine's
# LAN address and all its addresses, with the machine's network, and writes
# them to the machine-addresses volume the backend and the edge certificate
# writer read.
#
# Built from the repository root: the program is in the module
# planes/control/ctl, beside onprem-ai-ctl, because it runs the installer's
# own address detection. Pure Go, cross-compiled on the build machine's own
# architecture ($BUILDPLATFORM) for the image's ($TARGETARCH), never built
# under emulation, and statically linked: the image has no shell and no
# package manager beside the one program that runs.
FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
ARG TARGETOS
ARG TARGETARCH
# The one module of the repository the ctl module imports is the container
# admission control (a replace directive, no download): its reader of the
# machine's trusted-certificate-authorities folder, its checks of the
# container engine's proxy and trust store, and its SELinux label rules.
COPY planes/inference/container-admission-control/go.mod /src/planes/inference/container-admission-control/go.mod
COPY planes/inference/container-admission-control/enginesetup/ /src/planes/inference/container-admission-control/enginesetup/
COPY planes/inference/container-admission-control/trustedauthorities/ /src/planes/inference/container-admission-control/trustedauthorities/
COPY planes/inference/container-admission-control/selinuxrules/ /src/planes/inference/container-admission-control/selinuxrules/
WORKDIR /src/planes/control/ctl
COPY planes/control/ctl/go.mod planes/control/ctl/go.sum ./
RUN go mod download && go mod verify
COPY planes/control/ctl/ ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /machine-address-detector ./cmd/machine-address-detector \
    && mkdir -p /machine-addresses

FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
COPY --from=build /machine-address-detector /machine-address-detector
# The volume's mount point, owned by the user below: a new named volume mounted
# here takes this directory's owner, so the detector can write into it with no
# capability. The root file system itself is read-only in the compose files.
COPY --from=build --chown=1000:1000 /machine-addresses /var/lib/onprem-ai/machine-addresses
# Not root: the detector only reads the machine's interfaces and writes one
# file into its volume. It listens on no port and sends nothing.
USER 1000:1000
ENTRYPOINT ["/machine-address-detector"]
