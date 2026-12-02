# The container-admission-control as the control plane's compose stack runs it
# (-policy control-plane): the one service that holds the host's Docker socket,
# and it creates, starts and reads update-jobs only. The inference node runs the
# same binary natively (-policy inference-node); this image is the control
# plane's.
#
# The binary is pure Go, so it is cross-compiled on the build machine's own
# architecture ($BUILDPLATFORM) for the image's ($TARGETARCH), never built
# under emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
# The whole module, so a new package needs no line here; .dockerignore leaves
# out the tests, their data and what is not source.
COPY . ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /container-admission-control .

FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
COPY --from=build /container-admission-control /container-admission-control
# Root, deliberately: the Docker socket it is handed is root's, and this is
# the one component that reaches it. What it can ask the daemon for is the
# fixed update-job description in updatejob.go.
ENTRYPOINT ["/container-admission-control"]
CMD ["-policy", "control-plane", "-listen", ":2375"]
