# The load generator (onprem-ai-load-generator): a replica job's image. The
# inference node runs it next to a replica, on the replica's own network, to
# benchmark the engine; nothing else starts it, and no install pulls it
# (an on-demand image, built once per change of this folder,
# release/built-once-images.txt).
#
# Pure Go with no dependency beyond the standard library, cross-compiled on
# the build machine's own architecture ($BUILDPLATFORM) for the image's
# ($TARGETARCH), never under emulation, and statically linked: the image has
# no shell and no package manager beside the one program that runs.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:0a5f7fe796599ff487605987432e7619ae45beeb2fba4c2ce0b907879932aebf AS build
ARG TARGETOS
ARG TARGETARCH
# The version the program reports in its start record: the image's tag
# (release/built-once-images.sh tag), "dev" for a local build.
ARG VERSION=dev
WORKDIR /src
COPY go.mod ./
COPY . ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" -o /onprem-ai-load-generator ./cmd/onprem-ai-load-generator

FROM gcr.io/distroless/static-debian12@sha256:d75cdd72874d4790092fcb1b058493ecf6bb5bf2b2b897045b00ff01d91843f2
COPY --from=build /onprem-ai-load-generator /onprem-ai-load-generator
# Not root: the program needs no privilege. It sends requests to the endpoint
# it is given and reads the cached benchmark files the node mounts read-only at
# /benchmark-files, which the inference node's reader group (onprem-ai-readers,
# added to the job's container) may read whatever user the image runs as.
USER 1000:1000
ENTRYPOINT ["/onprem-ai-load-generator"]
