# Pull-through caches for model images and cached file sets

Status: proposed, 2026-12-02. The decisions D1–D4 are open.

## Why

Every inference node downloads its model images and cached file sets (model weights,
benchmark files) from the original source on its own. Ten nodes at one site that run
the same deploy profile download the same 15 GB engine image and the same 150 GB of
weights ten times, over the site's one uplink, from registries and hubs that rate-limit.
A replacement node, or a node whose cache was wiped, starts at zero again.

A site that wants to pay for that traffic once has no way to say so. The node's
`--software-release-url` names a mirror for the node's own software only; its help says
"License checks, model weights and Docker images do not use it". Air-gapped sites (#54
covers their updates) need a registry mirror, and private registries need credentials on
image pulls, but neither gives a node a cache to pull through.

## What a node downloads from today

| Source | Content | Verified by | How the node reaches it |
|---|---|---|---|
| OnPrem AI model storage (`onprem-ai`) | file sets | the repository's `SHA256SUMS`, signed (Sigstore), then each file's SHA-256 | short-lived signed URLs the control plane hands out |
| Hugging Face (`huggingface`) | file sets: public repositories, and gated and private ones with the access token an administrator stored | the SHA-256 the hub publishes for each file (the git blob id for a small file) | `resolve` answers a redirect to a signed CDN URL, which the node reads as the access grant |
| OCI artifact (`oci`) | file sets | the artifact's digest | in the contract only; the checker reports `model.weights-downloadable` |
| S3 | file sets | none yet | not a provider (see [Model weight providers](../architecture/model-weight-providers.md)) |
| Container registries (Docker Hub, `ghcr.io`, `nvcr.io`, others) | model images | the image digest, checked with an image inspect before `READY` | Docker pulls through the container admission control, anonymously |

In the built-in catalog's compose files, model images come from Docker Hub (`vllm`,
`onpremai`, `lmsysorg`, ...), `ghcr.io`, `nvcr.io` and one Baidu registry.

## Decisions

1. **The caches are not trusted.** Every byte a node keeps is already checked against a
   digest or a SHA-256 that comes from the control plane's desired state or from the
   provider's own listing, never from a cache. A cache can make a download faster or
   make it fail; it cannot put different bytes on a node. So a cache needs no signature,
   no trust root of its own and no change to the desired state's content: the control
   plane keeps sending the original references and digests.
2. **Model images pull through a registry mirror, by a fixed path convention.** With a
   mirror set, the node pulls `<mirror>/<registry>/<repository>@<digest>` (for a
   tag-only image, `:<tag>`), for example
   `registry.site.example/mirror/ghcr.io/vllm/vllm-openai@sha256:…`. Docker Hub images
   use `docker.io` as the registry (`docker.io/vllm/vllm-openai`). Any registry that
   proxies several upstream registries under a path prefix serves it: Harbor proxy-cache
   projects, Zot with on-demand sync, Artifactory, Nexus. Docker's own
   `registry-mirrors` setting is not used: it covers Docker Hub only.
3. **The node runs a mirrored image under the reference it pulled.** Docker records a
   digest reference only at pull time, and a local tag cannot recreate
   `ghcr.io/…@sha256:…`. So the node keeps the reference it pulled under beside the
   model image (a column on its model image record), finds the image's digest under that
   repository (`recordedDigestFor`), and creates the replica's containers from it. The
   digest, and so the image, is the same. The container admission control needs no
   change: it does not constrain a replica container's `Image`, and it already installs
   the trusted certificate authorities for the host a pull names (`registrycertificates.go`),
   so a mirror with a site certificate authority works.
4. **Cached file sets pull through a download cache addressed by SHA-256.** Both
   providers that download today end in one place: an access grant, a direct URL with the
   file's size and SHA-256, which `job_transfer.go` fetches with parallel range requests.
   With a cache set, the node sends each of those requests to the cache instead, with the
   grant's URL in a header (see "The download cache"). The cache keys by SHA-256, so a
   signed URL that changes on every request still hits. Only file bytes go through the
   cache: the snapshot (Hugging Face's tree listing, OnPrem AI's signed `SHA256SUMS`),
   which carries the hashes, is still read from the source. A forward proxy cannot do this:
   it sees only CONNECT tunnels, and it would key by URL.
5. **The node falls back, and says so.** When the mirror or the cache does not answer
   within 10 s, refuses, or delivers bytes that fail the check, the node downloads that
   image or file from the original source and reports it: an expected error on the node
   with the short headline "Cache not used" and, in its dialog, the cache, the reason and
   what to check. The download goes on. A site that must not reach the original sources
   blocks them in its firewall; the fallback then fails with both reasons.
6. **The settings are the node's, set from the control plane.** A cache serves the nodes
   on one network, and a fleet can span several sites, so each node has its own: two
   nullable columns on `inference_nodes`, which already holds the operator's choices for
   a node (`nickname`, `administrative_state`): `model_image_mirror` and
   `file_set_download_cache_url`. They reach the node as two string fields on
   `DesiredState`, as the fleet-wide error report settings in `control_plane_settings`
   do through `DesiredState.error_reports`, and take effect at the next pull; images and
   files already on the node are kept. The browser, the API, MCP and the CLI set them,
   for one node or several selected at once. No install flag: a node's first pull comes
   after it joined and received its desired state. Whether a fleet-wide default is added
   is D4.
7. **No credential reaches a cache from the node.** The node sends the cache only the
   grant's URL, which for OnPrem AI is a short-lived signed URL. A source that needs a
   credential in a header (a Hugging Face access token) is downloaded from the original
   source until D3 is decided. A private registry's credential is configured on
   the mirror, which then serves the node anonymously.

## The download cache

A small program, run by the site on any machine the nodes reach. One endpoint:

```
GET /v1/blobs/sha256/{hex}
  X-Origin-URL: <the access grant's URL>   (required)
  X-Expected-Size: <bytes>                 (required)
  Range: bytes=N-M                         (optional)
→ 200 / 206   the file's bytes
→ 400         a header is missing or malformed, or the origin's host is not allowed
→ 502         the origin refused or failed, or the bytes did not match {hex}; the body names which, the status and the reason
→ 504         the origin did not answer in time
```

- **A hit** serves the stored file, with ranges.
- **A miss** starts one download of the whole file from `X-Origin-URL` and serves each
  range as soon as its bytes are on disk, so a cold range never waits for the whole file.
  Concurrent requests for one hash share that download. A later request's newer
  `X-Origin-URL` (a refreshed grant) resumes it.
- **It checks what it stores.** The cache computes the SHA-256 while it writes and
  stores the file under `{hex}` only when it matches and has the expected size; a
  mismatch is discarded and answered 502. The node checks again.
- **Origins are an allowlist**, a setting of the cache: Hugging Face's hub and CDN hosts
  and the model storage host by default. A redirect from the origin is followed only to
  an allowed host.
- **Eviction** is least-recently-used, down to a size cap.
- **It logs no URL**: an origin URL is a signed URL; the cache logs the host and the hash.
- **HTTPS only.** The node checks the cache's certificate against the machine's trusted
  certificate authorities, like every other outbound connection.

## Layer by layer

| Layer | Change |
|---|---|
| Control plane database | `inference_nodes.model_image_mirror`, `inference_nodes.file_set_download_cache_url`, both nullable text |
| Contract | two string fields on `DesiredState`; `ModelImage.pulled_reference`; on `CachedFileSet`, the bytes that came from the cache |
| API, MCP, CLI, browser | the two settings on the node's Settings, for one or several nodes; the node's model images and file sets show where they came from |
| Inference node: model images | the pull reference, the reference recorded on the model image record, containers created from it, the fallback |
| Inference node: file sets | the cache in `job_transfer.go`, the fallback per file |
| Container admission control | none |
| Download cache | a new program (D1) |

## What this does not do

- **No peer-to-peer between nodes.** It would need nodes to accept inbound connections;
  a node only connects out.
- **No TLS interception** of the node's traffic.
- **No offline bundle.** Air-gapped installation (#54) stays its own work; a mirror and a cache filled in advance
  are what such a site points its nodes at.
- **No `oci` provider.** Once it exists, the registry mirror serves its artifacts
  without a change here.

## Phases

1. **Model image mirror.** The setting, the pull, the run from the pulled reference, the
   fallback. Before the convention is fixed, check it against Harbor and Zot in the
   machine end-to-end run.
2. **File set download cache.** The program, the node's use of it, the fallback.

## Open decisions

- **D1. Who ships the download cache.** (a) A program in this repository, published as an
  image with every release, which the site runs with Docker. (b) A role of the
  inference node program. (c) No program: document a third-party cache. (a) is the
  proposal: (b) runs a download service with the node's identity, and no third-party
  cache keys by SHA-256 with a per-request origin.
- **D2. Who may call the cache.** (a) Anyone who reaches it on the site's network,
  limited by its origin allowlist. (b) Only inference nodes, by their client
  certificate, which needs the control plane's trust bundle on the cache. (a) is the
  proposal for phase 2; (b) when a site asks for it.
- **D3. Hugging Face tokens.** Send gated repositories past the cache, or let the
  node pass the token to the cache. The proposal: past the cache, because the node sends the token to the hub alone.
- **D4. A default for all nodes.** Every other setting an operator gives nodes today is
  fleet-wide, in `control_plane_settings` (the error report directory and cap, the
  benchmark images). (a) Per node only, with selection of several nodes. (b) Fleet-wide
  only, two columns on `control_plane_settings`: simplest, but a node at another site
  waits out the fallback on every pull. (c) Both, the node's own value first. The
  proposal: (a); (c) when fleets with many nodes per site ask for it, since a default
  is a second place to look.

## The cold reads

Each by a fresh agent shown only the excerpt.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| Setting "Model image mirror", `registry.site.example/mirror`, with its description | Correct: a pull-through registry, `<registry>/<repository>` under the mirror, fallback. Asked whether a failed mirror is visible, whether a scheme or trailing slash is accepted, when it takes effect, how private registries authenticate | Passes with gaps. The fallback is reported (decision 5); the field refuses a scheme and a trailing slash, naming the form; the description says "at the next pull, images on the node are kept"; private registries authenticate at the mirror (decision 7). |
| Setting "File set download cache", `https://cache.site.example:8443` | Correct. Asked for the wait before the fallback, where the hash comes from, whether tokens are forwarded, TLS, and "does a file set name a cache, or a node?" | Passes with gaps. The description names the 10 s wait, that the hashes come from the source and never the cache, that no credential is sent, and that the certificate is checked against the machine's trusted authorities; "every node that names it" becomes "every node set to use it". |
| Setting "File set mirror", the same description (competing name) | Correct, as a pull-through cache | Passes. Not chosen: "mirror" reads as a full copy filled in advance, and this one fills on demand. "Mirror" stays the word for the registry, where it is the industry's. |
| `GET /v1/blobs/sha256/{hex}` with its headers and answers | Correct: a content-addressed pull-through cache. Asked whether the cache checks the hash, whether a miss writes to disk, whether a cold range waits for the whole file, redirects and the allowlist, eviction, who may call it | Passes with gaps. "The download cache" answers each; the 502 names a hash mismatch; who may call it is D2. |

## Related work

- #54 Air-gapped updates: update an installation without access to the release server.
- Not yet an issue in this repository: pulling container images from private registries,
  deploying an unpinned container image, and updating a cached model to a changed snapshot.
