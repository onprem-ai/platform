# SELinux Blocked the Update of a Podman Control Plane

> **Issue:** On a control plane that runs on Podman, an update from the
> Configuration page failed at once: "the update-job could not be created: the
> Docker socket did not answer the image pull: dial unix /var/run/docker.sock:
> connect: permission denied". Nothing changed, and the control plane kept
> running its release.
>
> **Root Cause:** SELinux. The container admission control runs in a container
> and reaches the container engine through the engine's socket. Docker's socket
> has a label that containers may use. Podman's socket
> (`/run/podman/podman.sock`) has the label `var_run_t`, which SELinux denies to
> a container (`container_t`). The install never uses this path, so it worked;
> only the update does.
>
> **Resolution:** The container admission control and the update job
> run without SELinux separation (`security_opt: label=disable`), the documented
> way to give a container an engine socket.

**Date:** 2026-11-04
**Release:** 5.0.0, updating to 5.0.1-rc.1
**Machine:** Rocky Linux 10.2, Podman 5.8.2, SELinux enforcing
**Fix:** the container admission control and the update job run with `label=disable`

---

## How we found it

The error report named a refused socket. The audit log on the machine named the
cause in one line:

```
avc: denied { write } for comm="container-admis" name="podman.sock"
  scontext=system_u:system_r:container_t:s0:c113,c313
  tcontext=system_u:object_r:var_run_t:s0 tclass=sock_file
```

`ls -lZ /run/podman/podman.sock` shows the label `var_run_t`.

## Why our tests did not find it

- The Podman tests covered the install, the inference node and a model that
  serves requests. Each of those talks to Podman from the host, as root, where
  SELinux allows it.
- Only the update talks to the socket from inside a container. We did not run
  an update from the UI on Podman before the release said Podman works.
- The test machine for CI runs Docker, where the same mount works.

## What we do differently

- **Test every path a container takes to the engine, on each engine.** A
  feature that works on Docker is not tested on Podman until it ran there,
  with SELinux enforcing. For Podman that means: install, update from the UI,
  update from the command line, uninstall.
- **A container that mounts an engine socket needs `label=disable` on
  SELinux machines.** The label of Podman's socket is not one a container may
  use, and relabelling the host's socket is not ours to do.
- **Read the audit log on a permission error.** `ausearch -m avc -ts recent`
  names the label that blocked an access. A "permission denied" on an
  SELinux machine with the right owner and mode is SELinux until shown
  otherwise.
- **A refused socket is not a wait.** The message said "try again in a
  moment", which cannot help. It must name the cause and be reported as a
  defect.
