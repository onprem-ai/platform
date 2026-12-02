# Build tools: built once per pin, outside the release

Status: proposed (2026-12-02). The separation from the runtime images is decided:
build tools get their own list and their own workflow.

## Why

Four programs we ship inside control plane images are third-party tools that we
compile from a pinned upstream commit with our own Go toolchain. Each image's
Dockerfile compiles its tool in a build stage, so every release candidate compiles
all four again, for both architectures, although their pins change a few times a
year:

| Tool | Pinned in | Build stage | Shipped as |
|---|---|---|---|
| llm-d endpoint picker | `planes/control/api-gateway/Dockerfile` (`LLM_D_COMMIT`) | `endpoint-picker` | `/opt/llm-d/epp` |
| docker compose | `planes/control/update-job/Dockerfile` (`COMPOSE_COMMIT`) | `compose` | `/usr/local/libexec/docker/cli-plugins/docker-compose` |
| docker CLI | `planes/control/update-job/Dockerfile` (`DOCKER_CLI_COMMIT`) | `docker-cli` | `/usr/local/bin/docker` |
| alertmanager's `amtool` | `planes/control/backend/Dockerfile` (`ALERTMANAGER_COMMIT`) | `alertmanager` | `/usr/local/bin/amtool` |

On v5.9.0-rc.1 the api-gateway image took 4.5 minutes and the update-job image 3.5,
most of it these compiles (`.github/workflows/publish.yml`, images-arch). A layer cache
(issue #465) shortens a rebuild, but it hides the problem instead of removing it: a
cache entry can be evicted at any time, and a hit or a miss is invisible in the
review of a change.

We compile these tools from source on purpose and keep doing so: upstream's release
binaries carry the Go standard library they were built with, and a Go fix reaches a
binary only when it is rebuilt ([Go fixes live in the binary][go-rebuild]). What we
stop doing is compiling them again when nothing about them changed.

## Decisions

- **D1. Build tools are not runtime images.** The control plane never starts a build
  tool; it starts the images that contain one. They get their own list and their own
  workflow, apart from the release images (`release/control-plane-images.txt`) and the
  runtime images built once per change of their source (`release/built-once-images.txt`:
  catalog-git, the load generators). The two kinds stay apart: a runtime image is in the
  release manifest; a build tool never is.
- **D2. One list.** `release/build-tools.txt` names each tool once: tool, source
  repository, pinned commit, and our Dockerfile for it under `release/build-tools/`.
  The Dockerfile pins its `golang` base image by digest, as today.
- **D3. Built once per key, by its own workflow.** `.github/workflows/build-tools.yml`
  runs when the list or one of those Dockerfiles changes, on main, and by hand. For
  each tool it computes the tag from both inputs, the first 12 hex characters of the
  pinned commit and of the Dockerfile's SHA-256, after the upstream version for the
  reader: `<version>-<commit 12>-<dockerfile 12>` (the inputs
  `release/built-once-images.txt` already keys on). It builds only a tag the registry
  does not hold yet, for linux/amd64 and linux/arm64, and pushes one
  multi-architecture image:
  `platform.registry.onprem.ai/platform/build-tools/<tool>:<version>-<commit 12>-<dockerfile 12>`.
  A tag is never pushed twice, so it never changes once it exists. A Go toolchain
  update changes the Dockerfile's `golang` digest, so the tag changes and the tool is
  compiled again with the new Go, exactly once.
- **D4. Images copy the binary, pinned by the index digest.** The build stages leave
  our image Dockerfiles; each becomes one line:

  ```dockerfile
  COPY --from=platform.registry.onprem.ai/platform/build-tools/llm-d-epp:v1.0.0-b9393d1a9f1d-1ab33acb27a5@sha256:<index digest> --chmod=755 /epp /opt/llm-d/epp
  ```

  The tag says what it is; the digest decides what is copied
  ([pin digests, not tags][pin-digests], [use digests][interrupt]). It is the index
  digest, so BuildKit takes the image of the architecture it builds for from one pin
  ([pin digests, not tags][pin-digests]). This repository already takes `uv` this way
  (`COPY --from=ghcr.io/astral-sh/uv:0.11.19@sha256:...` in the backend and api-gateway
  Dockerfiles), and Docker publishes binary-only images for exactly this use
  ([docker/compose-bin][compose-bin], [docker/buildx][buildx]). The Dockerfile
  reference allows `COPY --from` an image, a stage or a named context
  ([Dockerfile reference][dockerfile-ref]).
- **D5. A pin moves by pull request.** When the workflow pushes a new key, it opens a
  pull request that changes the `@sha256` pins in the image Dockerfiles. A person
  reviews it like a lockfile update: the supply-chain rule's 7-day wait applies to the
  upstream commit (SECURITY.md). A digest pin without an update path would freeze
  security fixes out ([pin digests, not tags][pin-digests]).
- **D6. The scans stay where they are.** Every runtime image is still scanned in every
  release and twice a week (`container-images.yml`), with the build tools' binaries
  inside it. A build tool with a known finding fails the image that carries it, as
  today.
- **D7. The registry is public.** `platform.registry.onprem.ai` serves pulls without a
  login, so a developer's local build (`dev/build-control-plane-images.sh`) and the
  development stack copy the same pinned binaries the release does.

## What we considered and did not take

- **Upstream's own binary images** (`docker/compose-bin`): built with upstream's Go,
  so a Go standard library fix would wait for upstream. We compile from source for
  that reason ([Go fixes live in the binary][go-rebuild]).
- **A layer cache only** (`type=gha` or `type=registry`, `mode=max`): it makes a
  rebuild faster but never removes it, an evicted entry silently costs the full
  compile, and cached layers can keep shipping stale content
  ([cache and insecure images][pythonspeed], [stale cached layers][vergil-304],
  [layer caching risks][safeguard], [cache backends][cache-backends]). The release
  keeps its cache for our own code; build tools do not depend on it.
- **Named build contexts** (`--build-context epp=docker-image://...@sha256`)
  ([build context][build-context], [buildx build][buildx-build]): the same pin, but
  passed by the caller of the build instead of written in the Dockerfile. Every
  caller (release, pull request check, local build, machine e2e) would have to pass it
  identically. The pin belongs in the Dockerfile, where a review sees it.
- **A package pipeline** (melange and apko, as Wolfi does): fully reproducible images
  with complete SBOMs, but a second build system for four binaries
  ([apko and melange][apko], [Wolfi with Dockerfiles][wolfi]).

## Plan

1. `release/build-tools.txt`, the four Dockerfiles under `release/build-tools/` (the
   build stages moved as they are), and `build-tools.yml`. The workflow builds and
   pushes the four images once and prints their index digests.
2. The image Dockerfiles copy from the pinned images; their build stages are removed.
   `dev/build-control-plane-images.sh` checks that every `build-tools/` reference in a
   Dockerfile names a tool of the list and carries a digest.
3. The workflow opens the pin-update pull request on a new key (D5).

Separate from this proposal: the vmagent binary, which every release fetches and
uploads again under its own version; and the load generators, which leave the release
(decided 2026-12-01) and become runtime images built once per change of their own
source.

## Open

- Whether the pin-update pull request comes from the workflow itself or from Renovate,
  which already reads `@sha256` pins in Dockerfiles ([pin digests, not tags][pin-digests]).

## The cold reads

A fresh reader with no access to the repository read two excerpts: the header and two
lines of `release/build-tools.txt`, and the `COPY --from=.../build-tools/llm-d-epp:...`
line, with the tag then written `v1.0.0-1ab33acb27a5`.

| Excerpt | Reading | Verdict |
|---|---|---|
| The list | A manifest of pinned upstream tools; a script builds each at its commit and pushes it; the file itself is only read | Matches |
| The `COPY` line | Copies one binary from a prebuilt image pinned by digest; writes nothing; `build-tools` is a build-time image customers do not run | Matches |
| The tag | "The suffix `1ab33acb27a5` does not match the commit `b9393d1`; which commit built it?" | Misread. The suffix was the Dockerfile's hash. The tag now names both inputs, `v1.0.0-b9393d1a9f1d-1ab33acb27a5` (D3) |
| Tag overwrite | "A pushed tag can be overwritten" | Ruled out in D3: a tag is pushed once and never changes |

The reader's questions before adding a line (full commit, 7-day age, licence, who
reviews the Dockerfile) are the supply-chain review D5 asks for.

## References

- [dockerfile-ref]: Docker, Dockerfile reference, `COPY --from`: https://docs.docker.com/reference/dockerfile/
- [build-context]: Docker, build context and named contexts: https://docs.docker.com/build/concepts/context/
- [buildx-build]: Docker, `docker buildx build`, `--build-context`: https://docs.docker.com/reference/cli/docker/buildx/build/
- [compose-bin]: Docker Hub, `docker/compose-bin`, a binary-only, non-runnable image: https://hub.docker.com/r/docker/compose-bin
- [buildx]: Docker, buildx README, `COPY --from=docker/buildx-bin`: https://github.com/docker/buildx
- [pin-digests]: `COPY --from` external images: pin digests, not mutable tags: https://oneuptime.com/blog/post/2026-08-03-copy-artifacts-external-images-pin-digests/view
- [interrupt]: Use digests, not tags, in your Dockerfiles: https://interrupt.sh/blog/dockerfile-tags/
- [go-rebuild]: The fix lives in your Go binary, not in your Docker image: https://jrobineau.com/en/blog/2026-11-02-go-emudhra-rebuild-binaries.html
- [pythonspeed]: Avoiding insecure images from Docker build caching: https://pythonspeed.com/articles/docker-cache-insecure-images/
- [vergil-304]: Docker build cache serves stale apt-get upgrade layers: https://github.com/vergil-project/vergil-containers/issues/304
- [safeguard]: Docker layer caching security risks: https://safeguard.sh/resources/blog/docker-layer-caching-security-risks
- [cache-backends]: docker buildx cache backends reference: https://latchkey.dev/learn/command-reference/docker-buildx-cache-reference
- [apko]: apko and melange: distroless OCI images: https://rawkode.academy/read/apko-melange-tutorial
- [wolfi]: Chainguard, creating Wolfi images with Dockerfiles: https://edu.chainguard.dev/open-source/wolfi/wolfi-with-dockerfiles/
- Hacker News, Dockerfile best practices discussion (periodic uncached rebuilds): https://news.ycombinator.com/item?id=20381388

[dockerfile-ref]: https://docs.docker.com/reference/dockerfile/
[build-context]: https://docs.docker.com/build/concepts/context/
[buildx-build]: https://docs.docker.com/reference/cli/docker/buildx/build/
[compose-bin]: https://hub.docker.com/r/docker/compose-bin
[buildx]: https://github.com/docker/buildx
[pin-digests]: https://oneuptime.com/blog/post/2026-08-03-copy-artifacts-external-images-pin-digests/view
[interrupt]: https://interrupt.sh/blog/dockerfile-tags/
[go-rebuild]: https://jrobineau.com/en/blog/2026-11-02-go-emudhra-rebuild-binaries.html
[pythonspeed]: https://pythonspeed.com/articles/docker-cache-insecure-images/
[vergil-304]: https://github.com/vergil-project/vergil-containers/issues/304
[safeguard]: https://safeguard.sh/resources/blog/docker-layer-caching-security-risks
[cache-backends]: https://latchkey.dev/learn/command-reference/docker-buildx-cache-reference
[apko]: https://rawkode.academy/read/apko-melange-tutorial
[wolfi]: https://edu.chainguard.dev/open-source/wolfi/wolfi-with-dockerfiles/
