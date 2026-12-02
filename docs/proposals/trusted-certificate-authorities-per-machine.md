# One trusted-certificate-authorities folder per machine

Status: proposed. The decisions A1–A6 are
taken (2026-11-20). The decision D1 is open.

## Why

v5.6.0 tells the operator: "put your certificate authority into
`/opt/onprem-ai/control-plane/trusted-certificate-authorities/`". Behind a
proxy that inspects TLS, that is not enough. The folder covers only the
outbound connections of the control plane's own containers:

| Connection | Who opens it | Trusts the v5.6.0 folder? |
|---|---|---|
| License, updates, model storage, single sign-on, git catalogs | control plane containers | yes |
| Control plane image pulls | Docker or Podman on the control plane machine | **no** |
| Model downloads (Hugging Face, onprem.ai model storage) | `onprem-ai-node` | **no** |
| Node software updates, license address check | `onprem-ai-node`, root updater | **no** |
| Connection to the control plane | `onprem-ai-node` | **no** (system roots or the pinned root) |
| Model and node image pulls | Docker or Podman on the node machine | **no** |

Nothing in v5.6.0 writes the host trust store or the container engine's
`certs.d`. The operator must find and do every other step by hand, on every
machine. The guides say so, but the folder's name promises more.

## Decisions

- **A1. One folder per machine:** `/etc/onprem-ai/trusted-certificate-authorities/`.
  Each machine trusts what is in its own folder. The control plane and the
  inference node on one machine read the same folder.
- **A2. No push.** The control plane never sends its folder to the inference
  nodes. Machines are in different networks and can need different
  certificate authorities. A machine's folder is like its network settings:
  the person who runs the machine sets it.
- **A3. A fixed path, no override.** No environment variable or flag changes
  the path. A symlink or a bind mount covers an operator who keeps the files
  elsewhere.
- **A4. The v5.6.0 path is removed.** No fallback, no migration: nobody uses it
  yet.
- **A5. The host trust store is never changed.** The platform writes only its
  own files: one file per registry in the container engine's `certs.d`, and
  its own TLS clients.
- **A6. Unsafe files are refused.** A folder or a file that group or others
  can write, or a file whose owner is not the folder's owner, is not trusted
  (see "The rules").

On macOS (control plane only), Docker Desktop does not share `/etc` with its
containers. The folder there is
`/Users/Shared/onprem-ai/trusted-certificate-authorities/`, the same parent as
the control plane's install directory on a Mac.

## The rules

Every reader uses the same rules. This is the v5.6.0 rule set plus A6:

1. Only files that end in `.pem` or `.crt` are read. A dot file is skipped in
   silence. Every other file is named as ignored.
2. A file must hold at least one PEM certificate, and every PEM block in it
   must decode. Every certificate in it must parse.
3. **New (A6):** the folder must not be writable by group or others. A file
   must not be writable by group or others, and its owner must be the folder's
   owner. The installers create the folder `root:root 0755`, so in practice
   every file is root's. A refused file is named with its reason. The other
   files are still trusted.
4. A missing folder is the one silent case: only the system roots are trusted.

Rule 3 also fixes a v5.6.0 weakness. There the folder is created `1000:1000`
(the control plane containers' user). On many Ubuntu machines, uid 1000 is the
first person's login, so that person could add a trusted certificate
authority without root.

The Go rules live in one package,
`planes/inference/container-admission-control/trustedauthorities`. The node,
container admission control and `onprem-ai-ctl` import it. The directory-preparation
image already copies a package of that module in the same way. The Python
reader in the control plane backend
(`control_plane/trusted_certificate_authorities.py`) implements the same rules.
The tests of both readers use the same cases.

## The control plane

- `onprem-ai-ctl install` creates the folder `root:root 0755` when it does not
  exist. The operator can create it and copy files in before the first
  install.
- `.env` gets `TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY`, written by
  `onprem-ai-ctl` from the operating system's fixed path. It is not an
  operator setting: every run writes it again. The compose file mounts
  `${TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY:-/etc/onprem-ai/trusted-certificate-authorities}`
  read-only, where the v5.6.0 folder was mounted. The bundle writer and the
  backend stay as they are.
- `directory-preparation` gives the folder the SELinux type `container_file_t`
  at every start, so the containers can read it. It also keeps the owner and
  mode `0:0 0755`. It no longer creates a folder in the install directory.
- **Image pulls.** Before every pull that `onprem-ai-ctl` runs on the machine
  (`install`, `update`, `start` and `restart`), it writes the folder's usable
  certificates into one file per registry that the release's images come from:
  - Docker: `/etc/docker/certs.d/<registry>/onprem-ai-trusted-certificate-authorities.crt`
  - Podman: `/etc/containers/certs.d/<registry>/onprem-ai-trusted-certificate-authorities.crt`

  The engine reads these files at each pull, so no engine restart is needed. A
  `.crt` file in that directory is added to the system roots, never used
  instead of them. When the folder holds no usable certificate, the files are
  removed. `onprem-ai-ctl uninstall` removes them too. The platform never
  changes or removes a file that it did not write.
- The update job (a container that mounts only the install directory) does not
  write these files. They stay as the last run on the machine wrote them. A
  release that pulls from a registry the machine has no file for yet gets it at
  the next `start`. Until then, `sudo onprem-ai-ctl update` on the machine
  writes it.
- Messages, the Certificates card and the guides name the new path.

## The inference node

- `onprem-ai-node install` creates the folder `root:root 0755` when it does
  not exist.
- **Its own connections.** The node runs as `onprem-ai` with
  `ProtectSystem=full`: it can read `/etc`, but it cannot write it. It trusts
  the system roots plus the folder's usable certificates in every outbound TLS
  connection:
  - every HTTP client the outbound proxy configures
    (`outboundproxy.ConfigureTransport`): model downloads, software updates,
    the public address check;
  - the connection to the control plane (`nodeidentity`'s system roots):
    joining, the management stream, file transfers, the API tunnel, metrics,
    error reports, leaving, and `doctor`;
  - the root updater's downloads.

  The node reads the folder at start. A change takes effect after
  `sudo systemctl restart onprem-ai-node`.
- **Image pulls.** Container admission control already runs as root and
  forwards every image pull of the node (`POST /images/create`). Before it
  forwards a pull, it writes the same `certs.d` file for that image's
  registry, as above. So a registry that a new deploy profile names is covered
  at its first pull, with no list to keep. It reads the folder at each pull,
  so a change takes effect at the next pull.
- `onprem-ai-node doctor` lists the trusted certificates (file, subject,
  expiry) and every refused file with its reason.

## Docker Hub on Docker (D1, open)

Docker never reads `certs.d` for Docker Hub (`docker.io`). It uses the system
roots alone (moby `lookupV2Endpoints`: `tlsconfig.ServerDefault()`). Podman
reads `certs.d/docker.io/`. So on Docker, behind a proxy that inspects TLS,
every Docker Hub pull fails until the host trust store trusts the proxy's
certificate authority. This affects seven control plane images (`postgres`,
`redis`, `garage`, `rustfs`, `victoria-metrics`, `vmalert`, `alertmanager`)
and the model images that come from Docker Hub (for example `vllm/vllm-openai`).

Options:

- **D1-a. Serve the control plane's third-party images from
  `platform.registry.onprem.ai`**, as `catalog-git` already is. The control
  plane then pulls from one registry, which `certs.d` covers. Model images from
  Docker Hub stay a gap on Docker.
- **D1-b. Write the host trust store, on Docker only, for Docker Hub only**,
  and restart Docker. This contradicts A5 and restarts every container on the
  machine.
- **D1-c. Name it clearly.** The pull error and `doctor` say: "Docker does not
  read certs.d for Docker Hub. Add the certificate authority to this machine's
  trust store, then restart Docker." The documented step stays manual.

This change implements D1-c. D1-a is recommended as the next step.

## Not in this change

- The control plane does not show each node's trusted certificate
  authorities. That needs a new field in the node's report (proto). `doctor`
  on the node shows them.
- The browsers: unchanged (guide "Trusting the control plane in your browser").

## Tests

- The shared Go package and the Python reader: the same cases (each rule, the
  new owner and mode rule, a missing folder, an unreadable folder).
- `onprem-ai-ctl`: the folder is created; `.env` names it; the `certs.d` files
  are written for each registry before the pull, for Docker and for Podman,
  replaced when the folder changes, removed when it is empty and at uninstall;
  a file the platform did not write is never touched.
- The node: an HTTP client and the control plane connection trust a server
  signed by a certificate authority from the folder, and refuse it without
  the folder.
- Container admission control: a pull writes the file for its registry before
  it is forwarded; Docker Hub on Docker gets no file and no error.
- `planes/control/deploy/test-render-compose.sh`: the new mount.
