# vLLM Dies at Start With SIGILL on an Intel Core Node: Kernel Caches Baked In on Another CPU

> **Finding:** a replica of the Qwen3.8 Flash Next (abliterated) 1-GPU profile loaded its
> 95 GiB of weights, then died one second after `b12x planning moe.decode: 0/184 ready …
> 81 cached, 0 compilations`. The API server only said `Engine core initialization failed.
> See root cause above. Failed core proc(s): {}`; there was no root cause above, no Python
> traceback, exit code 1. Three starts failed the same way. The kernel log held the reason:
> `traps: VLLM::EngineCor[6085] trap invalid opcode`, a **SIGILL**: the engine executed a
> CPU instruction that this node's CPU does not have.
>
> **Root cause (strongly indicated, not yet proven):** the image
> `onpremai/vllm-qwen38-flash-next:20261121-1gpu` bakes in the kernel caches of a replica
> warmed on another host (`/root/.cache/b12x`, `/root/.triton/cache`,
> `/root/.nv/ComputeCache`; the image's sources are in `runtime/` of
> the deployment catalog card `nvidia-rtx-pro-6000-blackwell/qwen38-flash-next-nvidia-fp4-1m`). The crash
> comes exactly when b12x starts using those caches. The node is an Intel Core machine
> (ASUS W680 board); a node of the same class has `avx2 avx_vnni` and no AVX-512. If the
> cache holds host-side code built for the warming host's CPU, a CPU without those
> instructions stops at the first one.
>
> **Resolution:** open. A test card that starts the same profile with empty caches
> (`HOME`, `XDG_CACHE_HOME`, `TRITON_CACHE_DIR`, `CUDA_CACHE_PATH` → an empty folder,
> `PYTHONFAULTHANDLER=1`) is in
> [onprem-ai/deployment-catalog-tests](https://github.com/onprem-ai/deployment-catalog-tests).
> If it starts, the baked cache is the cause: warm and bake caches on the lowest CPU we
> support (or build host code for a fixed level such as `x86-64-v3`), and state the CPU
> requirement in the profile.

**Date:** 2026-11-25, 13:24, 13:46 and 14:08 UTC (three starts)
**Node:** `host-d`, migrated the same day from the legacy platform to 5.7.0
**Hardware:** ASUS Pro WS W680-ACE IPMI, Intel Core CPU (flags not captured on this node),
62 GiB RAM, NVIDIA RTX PRO 6000 Blackwell Workstation Edition
**Same-class node (for the CPU flags):** `host-e`, ASUS W680, Intel Core i7-14700KF:
`avx2 avx_vnni`, no `avx512*`, no `amx*`
**Software:** platform 5.7.0; kernel 6.17.0-35-generic; NVIDIA driver 595.71.05 (first two
starts), 615.71.09 (third start)
**Image:** `onpremai/vllm-qwen38-flash-next:20261121-1gpu@sha256:3973fb58de0b6d8bb0a6569e185ba1cbf61b41ed3d8f1d8038bc6ca3f6cb3593`
(CUDA 13.4.1, built for driver 615.65), card measured on a Server Edition card with
driver 595.71.05

---

## Timeline (UTC)

| Time | Event |
|---|---|
| 13:21:52 | First replica container starts |
| 13:23:23 | `Loading weights took 43.73 seconds`; `Model loading took 71.71 GiB memory` at 13:23:58 |
| 13:24:07 | `b12x weights preparation uses 8 compiler workers` |
| 13:24:07 | `b12x planning moe.decode: 0/184 ready, candidates 0/1 prepared, 0 measured, 81 cached, 0 compilations, 0:00` |
| 13:24:08 | API server: `[shutdown] Process manager: send sigterm to process EngineCore`, then `RuntimeError: Engine core initialization failed … Failed core proc(s): {}` |
| 13:24:11 | Container exits with code 1; error report `01a212e0-e63e-7e75-8d77-4b4350076756` |
| ~13:44 | 16 GiB swap added (first theory: host memory) |
| 13:44:29 | Second start; at 13:46:50 the identical b12x lines, dies at 13:46:55; error report `01a212f5-b3b4-798f-aa83-79addb3d1093` |
| 14:05:38 | NVIDIA driver updated to 615.71.09 (second theory: driver too old for the image) |
| 14:08:00 | Third start dies at the same point; kernel: `traps: VLLM::EngineCor[6085] trap invalid opcode ip:7e607c3cf291 sp:7ffd63ddccb0 error:0` |

## Symptoms

- The replica fails during "Deploying", every time at the same log line, after the weights
  are on the GPU.
- The engine log ends with the b12x planning line; the next line is the API server
  shutting the engine down. No traceback from the engine process, no `CUDA error`, no
  `OutOfMemoryError`.
- `Failed core proc(s): {}`: the API server saw the engine core go away, not report a
  failure.
- Docker: state `exited`, exit code 1, `OOMKilled: false`; the node's timeline has
  `container die` and no `container oom`.
- `journalctl -k` / `dmesg -T`: one `trap invalid opcode` line per failed start, process
  name `VLLM::EngineCor`. The error report does not include it.

## Root cause

`trap invalid opcode` is the kernel's message for SIGILL from user space: the process
executed an instruction the CPU cannot decode. A process killed by SIGILL in native code
leaves no Python traceback, which matches the log.

The instruction comes from code that runs right when b12x starts preparing its kernels from
cache (`81 cached, 0 compilations`). The image's build notes say what that cache is: the
three cache directories of a replica warmed on the test host, added as one layer
(`runtime/README.md` of the deployment catalog card `nvidia-rtx-pro-6000-blackwell/qwen38-flash-next-nvidia-fp4-1m`,
"The caches depend on …
the engine's code and the GPU"). The CPU is not on that list, but b12x and Triton compile
host-side launcher code as well as GPU kernels; compiled for the warming host's CPU (for
example `-march=native` on a CPU with AVX-512), that code runs fine there and stops with
SIGILL on an Intel Core CPU, which has no AVX-512.

Not yet proven: which file holds the instruction, and the warming host's CPU. Ways to prove
it: the test card (empty caches) starting on the same node; or a scan of the cache layer's
shared objects for AVX-512 instructions (`zmm` registers in `objdump -d`).

## What it was not

- **Host memory.** First theory, from `VLLM_PLE_CPU_OFFLOAD=1` (26.8 GiB PLE table in host
  memory), a 40 GiB container limit and no swap. Ruled out: no OOM event in Docker or in
  the kernel log, and the second start failed the same way with 16 GiB swap.
- **The NVIDIA driver.** Second theory: the image is built for CUDA 13.4 / driver 615 and
  the node ran 595. Ruled out: the third start failed the same way on 615.71.09, and the
  profile was measured on 595.71.05. The driver update stayed (it is the branch the image
  was built for).

Both theories were built from the engine log alone. The kernel log had the answer from the
first crash on.

## Fix and prevention

- **Now:** run the profile with empty caches (test card above). The first start compiles
  every kernel on the node (about 22 minutes on the test host); warm it, then bake that
  node's caches into an image for this CPU class (`export-cache.sh`, `add-cache-layer.sh`).
- **Image builds:** warm the caches on the lowest CPU the profile supports, or make b12x
  and Triton build host code for a fixed level (`x86-64-v3`) instead of the build host's
  CPU. Record the warming host's CPU and flags in the build notes.
- **Profiles:** `hardware.cpu` states only `architecture: amd64`. A profile whose image
  needs CPU extensions should state them, so the deploy refuses an unsuitable node with a
  clear reason instead of a crash loop.
- **Error reports:** when a replica container dies without a traceback, add the kernel log
  lines for its processes (`trap invalid opcode`, `segfault`, `general protection`, OOM) to
  the report. Here they were the only evidence.

## How to recognise it

```bash
sudo dmesg -T | grep -iE 'trap invalid opcode|segfault|general protection' | tail
grep -o -w -E 'avx512[a-z_0-9]*|amx[a-z_0-9]*|avx2|avx_vnni' /proc/cpuinfo | sort -u
```

An engine that dies with no traceback and `Failed core proc(s): {}` died from a signal:
read the kernel log before any other theory.
