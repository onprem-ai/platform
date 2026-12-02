# SELinux Logged a Docker Denial Every 30 Seconds, and Nothing Was Broken

> **Issue:** On a control plane that runs on Docker with SELinux enforcing, the
> journal showed "SELinux is preventing /usr/bin/docker from using the
> nnp_transition access on a process" every 30 seconds, since the install.
> `sealert` counted 35,583 alerts in 4 days. Every service was running and
> healthy.
>
> **Root Cause:** The keeper's unit (`onprem-ai-control-plane.service`) sets
> `NoNewPrivileges=yes`. On every check, the keeper runs `docker compose ... ps`.
> The distribution policy moves a process that runs `docker` from
> `unconfined_service_t` to `container_runtime_t`. Under no-new-privileges,
> SELinux denies that move, because `container_runtime_t` is not bounded by
> `unconfined_service_t`. The kernel keeps the old domain and the exec
> succeeds, so the denial is noise.
>
> **Resolution:** Open. Until it is fixed, the denial is expected on every
> SELinux machine with the control plane, and it is harmless.

**Date:** 2026-11-20
**Release:** 5.5.0
**Machine:** a customer machine, Rocky Linux 10.2, Docker, SELinux enforcing, 2x RTX PRO 6000 Blackwell Server Edition
**Fix:** open

---

## How we found it

A routine health check of the machine read the error priority of the journal.
Every 30 seconds it held three lines from `setroubleshoot`:

```
SELinux is preventing /usr/bin/docker from using the nnp_transition access on a process.
```

The `sealert` entry named the source and the target:

```
Source Context   system_u:system_r:unconfined_service_t:s0
Target Context   system_u:system_r:container_runtime_t:s0
Source Path      /usr/bin/docker
Alert Count      35583
First Seen       2026-11-16 10:07:50 CET
```

`unconfined_service_t` is the domain of a systemd service without its own
policy. The `SYSCALL` records of the denied `docker` processes have
`ppid=3718`. PID 3718 is `/opt/onprem-ai/control-plane/bin/onprem-ai-ctl run`
in `onprem-ai-control-plane.service`, and `/proc/3718/status` shows
`NoNewPrivs: 1`. The `EXECVE` record shows the command:

```
docker compose --project-name onprem-ai-control-plane
  --project-directory /opt/onprem-ai/control-plane ps --all --format json
```

## Why it is harmless

The records that share the serial of one denial show the result:

```
SELINUX_ERR op=security_bounded_transition seresult=denied
  oldcontext=...unconfined_service_t:s0 newcontext=...container_runtime_t:s0
SYSCALL syscall=59 success=yes exit=0 comm="docker-compose"
  exe="/usr/libexec/docker/cli-plugins/docker-compose" subj=...unconfined_service_t:s0
```

The domain change is denied, the `execve` succeeds, and the process continues
in the old domain. `onprem-ai-ctl status` reported every service running, and
the health checks healthy.

The cost is in the logs: about 26,000 journal lines a day, one
`setroubleshootd` start per alert, and a flood that hides a real denial.

## Why our tests did not find it

- The CI machine and the developer machines run Ubuntu without SELinux.
- The Podman learning (`261104-podman-update-blocked-by-selinux.md`) made us
  read the audit log on a permission error. This denial causes no error, so no
  test and no error report points at it.

## What we do differently

- **Read the result, not only the denial.** For an `nnp_transition` denial,
  find the `SYSCALL` record with the same audit serial
  (`grep -F 'audit(<serial>)' /var/log/audit/audit.log`). `success=yes` means
  the program ran in the old domain. `success=no` with `exit=-1` (EPERM) means
  the exec failed and the denial is a fault.
- **`NoNewPrivileges=yes` and an engine CLI do not combine on SELinux.**
  `docker`, `docker-compose` and `podman` carry `container_runtime_exec_t`. A
  unit with `NoNewPrivileges=yes` that runs them logs one denial per call.
  Before a unit gets `NoNewPrivileges=yes`, check which programs it runs and
  their labels (`ls -Z`).
- **An install on an SELinux machine ends with an audit check.** After the
  install, `sudo ausearch -m avc,selinux_err -ts recent` must be empty. That
  check belongs in the Rocky Linux release test.
