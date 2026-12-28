# The Control Plane Install Failed on Rocky Linux 10.3 with Podman

> **Issue:** On a fresh Rocky Linux 10.3 machine with Podman and SELinux
> enforcing, the one-line install of 5.10.8 ended with exit code 1 and no
> control plane ran (issue #220).
>
> **Root Cause:** Five faults, each hidden behind the one before it:
> 1. The install did not start Podman's API socket, although the guide says it
>    does: the check started it only when no socket path was set, and on the
>    host a Podman machine always has one.
> 2. The secrets kept the data folder's SELinux type (`var_lib_t`), which a
>    container may not read: PostgreSQL stopped at
>    `/run/secrets/postgres_password: Permission denied`.
> 3. Rocky's `containers-common` mounts the machine's subscription folder at
>    `/run/secrets` in every container (`/usr/share/containers/mounts.conf`).
>    In a read-only container, crun then cannot create a secret's mount point
>    there: `crun: open .../merged/run/secrets/object_storage_secret_key: No
>    such file or directory`.
> 4. Podman ignores the `HEALTHCHECK` of an OCI image. The edge waits for
>    `inference-node-transport-endpoint` to be healthy, whose health check was
>    only in its image: compose stopped with "has no healthcheck configured".
> 5. Behind a running status, more SELinux denials: the backend could not read
>    the installed release's record (`var_lib_t`), and the trust bundle writer
>    could not read the machine's trust store (`cert_t`). And after
>    `firewall-cmd --reload`, port 443 stopped answering: the reload drops
>    Podman's network entries, so the edge could not reach Podman's name
>    server.
>
> **Resolution:** The install enables `podman.socket` (systemd starts it at
> every boot from then on; every other command only checks). When the engine
> confines its containers (Podman always, Docker only with SELinux enabled),
> it records a persistent SELinux rule (`semanage fcontext`) that gives `secrets/`,
> `state/`, `tls/` and the trusted-certificate-authorities folder the type
> `container_file_t`, and applies it with `restorecon -R -F`; files written
> later take their folder's type, and a relabel of the machine keeps it. The
> inference node records its rules with the same package
> (`container-admission-control/selinuxrules`). The keeper's start on the
> machine, after every install and update, enables netavark's
> `netavark-firewalld-reload.service` and files an error report when it cannot.
> The compose file gives object-storage a tmpfs at `/run/secrets`, is the one
> home of every health check (the images declare none), and runs the trust
> bundle writer with `label=disable`.

**Date:** 2026-12-28
**Release:** 5.10.8
**Machine:** Rocky Linux 10.3 cloud image in a KVM virtual machine, Podman
6.1.4, crun 1.31, netavark 2.1.0, docker-ce-cli 29.10.2 with
docker-compose-plugin 5.8.1, firewalld on, SELinux enforcing
**Fix:** issue #220

---

## How we found it

Each fault showed only after the one before was fixed, on the same machine:

```
sudo ausearch -m avc -ts recent
avc: denied { open } comm="bash" path="/run/secrets/postgres_password"
  scontext=system_u:system_r:container_t:s0 tcontext=unconfined_u:object_r:var_lib_t:s0
```

The crun error came back with a plain `podman run`, no compose:

```
podman run --rm --read-only -v /srv/t/x:/run/secrets/x:ro alpine cat /run/secrets/x   # fails
podman run --rm --read-only -v /srv/t/x:/run/secrets2/x:ro alpine cat /run/secrets2/x # works
podman run --rm --read-only --tmpfs /run/secrets -v /srv/t/x:/run/secrets/x:ro alpine cat /run/secrets/x # works
```

Only `/run/secrets` fails, the folder `mounts.conf` names.

`podman inspect` showed no health check on the transport endpoint, whose image
has one: the image is an OCI image, and the OCI image format has no field for
it.

After the install succeeded, `ausearch -m avc` still listed denials for
`release.json` and `tls-ca-bundle.pem`; the `nnp_transition` denials beside
them are the harmless kind
([261120](261120-selinux-nnp-transition-noise-control-plane-keeper.md)).

## Why our tests did not find it

- The automatic install tests run on Ubuntu with Docker only.
- The November test on Rocky Linux 10.2 with Podman 5.8.2 ran by hand, once.
  Whether those versions behaved differently is not known; the faults above
  are each explained on 10.3 alone.
- A healthy status does not show a denial that only degrades a feature (the
  installed release the backend reports, the machine's own certificate
  authorities in the trust bundle).

## What we do differently

- **Every folder of the machine a container reads has a label rule.** A
  label set on files alone is lost at the next relabel of the machine
  (`restorecon`, an autorelabel), and a container that Podman restarts on its
  own then fails. A new bind mount from the data folder goes into
  `dataFoldersContainersRead`; the install records its rule.
- **A health check lives in the compose file, and only there**: Podman does
  not see one in an image. The render test refuses an image that declares one,
  a health check switched off, and a service another waits for as healthy
  without one.
- **A read-only service with secrets has a tmpfs at `/run/secrets`.** The
  render test refuses one without it.
- **After an install on SELinux, read the audit log, not only the status.**
  `ausearch -m avc -ts today`, then each denial's `SYSCALL` record.
- **Reload firewalld once after an install on Podman**, and check the API port
  still answers.
- **Rocky Linux 10 with Podman, SELinux enforcing and firewalld needs its own
  machine test**: install, update from the UI and the command line, a broken
  release that goes back, and the ports after `firewall-cmd --reload`
  (issue #220).
