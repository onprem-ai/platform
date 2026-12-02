# 2026-11-10 - Initial Catalog Entry

**Goal:** Add an experimental single RTX PRO 6000 Blackwell catalog card for
`nvidia/NVIDIA-Nemotron-3.5-Super-VL-120B-A12B-NVFP4`. The H200 card
(`h200/nemotron-3-5-super-vl-120b-a12b-nvfp4`) uses the same weights.

## Research

The Hugging Face repository was inspected at commit
`da5b2650a835292c678994a1fa3fb653250fb508`. The files the card lists are
75,061,188,509 bytes (69.9 GiB); the H200 card's journal entry describes the
repository and the architecture.

The model card lists "1x NVIDIA RTX PRO 6000 | vLLM | Text, image; 1M-token
context; MTP with 5 draft tokens", but it prints no command for it. Its only
single-GPU vLLM commands are the DGX Spark command (one sequence, a LiLiCorr
drafter, `--gpu-memory-utilization 0.75` of unified memory) and the H100/H200
command. For local RTX PRO 6000 use it also points to llama.cpp and Unsloth.

The RTX PRO 6000 is Blackwell (SM 12.0). The card states the quantized model
runs as W4A4 on Blackwell, so this GPU uses FP4 compute, unlike the H200.

## Decisions

- Marked the card `experimental`: no deployment or inference has run on an
  RTX PRO 6000 yet, and the command is not NVIDIA's own.
- Pinned the same Hugging Face revision and the same
  `vllm/vllm-openai:v0.32.0` manifest as the H200 card.
- Started from NVIDIA's single-GPU Hopper command and changed what the model
  card's RTX PRO 6000 entry differs in: 5 MTP draft tokens and no video
  (`--limit-mm-per-prompt '{"image": 1, "video": 0}'`).
- Lowered `--max-num-seqs` from 128 to 32 and `--max-num-batched-tokens` from
  16384 to 8192: about 15 GiB stays beside 70 GiB of weights, against about
  55 GiB on the H200. These are estimates for the first run, not measured
  limits.
- Booked 90 GiB as the hardware booking, the catalog's usual figure for a
  single RTX PRO 6000 card; with no engine booking, the deploy writes vLLM's
  share from it (0.94 of the GPU). A measurement sets the engine booking.
- Smoke test, license and prefix caching as on the H200 card.

## Risks

- The vision encoder, the MTP layer and the CUDA graphs may not fit at this
  booking. If the engine fails to start, lower `--max-num-seqs` first, then
  the CUDA graph capture size.
- vLLM's FP4 MoE kernels on SM 12.0 differ from those on GB200 (SM 10.0). The
  previous Nemotron 3 Super card on this GPU crashed with MTP on vLLM 0.17.1
  (its journal, 2026-04-06); the first run must use MTP under sustained load,
  not only single requests.

## Next

- Deploy on an RTX PRO 6000, confirm load, and run text, image and tool-call
  requests under concurrent load.
- Measure the GPU memory (`measure-gpu-memory` skill), set the engine booking,
  and record a benchmark file.
