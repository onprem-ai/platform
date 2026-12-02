# The inference node transport endpoint, a service of the control plane's
# compose stack beside the edge proxy (README.md).
#
# Built from the repository root: the endpoint imports the inference node
# transport module (contracts/transport/go), the same code the lifecycle
# manager dials with. Pure Go, cross-compiled on the build machine's own
# architecture ($BUILDPLATFORM) for the image's ($TARGETARCH), never built
# under emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY contracts/transport/go/ contracts/transport/go/
COPY planes/control/inference-node-transport-endpoint/go.mod planes/control/inference-node-transport-endpoint/go.sum planes/control/inference-node-transport-endpoint/
WORKDIR /src/planes/control/inference-node-transport-endpoint
RUN go mod download && go mod verify
COPY planes/control/inference-node-transport-endpoint/*.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /inference-node-transport-endpoint .

FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
COPY --from=build /inference-node-transport-endpoint /inference-node-transport-endpoint
# Not root: the certificate writer runs as uid 1000 and writes its keys 0600,
# and this endpoint reads its own key from that volume, so it runs as the same
# uid. It listens on an unprivileged port and writes nothing.
USER 1000:1000
ENTRYPOINT ["/inference-node-transport-endpoint"]
HEALTHCHECK --interval=10s --timeout=5s --retries=6 CMD ["/inference-node-transport-endpoint", "-health"]
