# directory-preparation: the control plane's one-shot root container that
# prepares the directories the services running without root need, at every
# start, before they start (planes/inference/directory-preparation, its
# control-plane policy: the program is one module, standard library only, with
# one policy per plane). It runs as root, with no network and only the
# capabilities to create directories and change their owner and mode; it
# never deletes, moves or follows a link (its -h says so).
#
# The binary is pure Go, so it is cross-compiled on the build machine's own
# architecture ($BUILDPLATFORM) for the image's ($TARGETARCH), never built
# under emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS build
ARG TARGETOS
ARG TARGETARCH
# The one module it imports besides the standard library is the container
# admission control's (a replace directive, no download), copied whole so a new
# package of it needs no line here; .dockerignore leaves out its tests.
COPY planes/inference/container-admission-control/ /src/planes/inference/container-admission-control/
WORKDIR /src/planes/inference/directory-preparation
COPY planes/inference/directory-preparation/ ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /directory-preparation ./cmd/directory-preparation

FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
COPY --from=build /directory-preparation /directory-preparation
# The list is part of the image, like the program: the release's own, pinned by
# the image's digest, and read-only inside the container.
COPY planes/control/deploy/directory-preparation.list /etc/directory-preparation.list
# Root, deliberately: giving a directory to another user needs it. What it may
# change is the list the release ships, inside the one area it is handed.
ENTRYPOINT ["/directory-preparation"]
CMD ["-policy", "control-plane", "-list", "/etc/directory-preparation.list", "-area", "/prepared"]
