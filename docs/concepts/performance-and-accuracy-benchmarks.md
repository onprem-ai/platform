---
title: Performance and Accuracy Benchmarks
order: 9
description: The two families of benchmark figures a model's page shows, performance (how fast) and accuracy (how correct), which benchmark file carries which, and which of them the platform measures itself.
---

Every benchmark figure on a model's page answers one of two questions:

| Family | Question | Figures |
|---|---|---|
| Performance | How fast does the model serve on its GPUs? | throughput and latency at each concurrency level, the capacity tiles |
| Accuracy | How correctly does the model do the work? | the olmOCR-Bench score, the share of correct decisions, the pass rate of agentic tasks |

## Which file carries which figures

A deploy profile keeps each benchmark run as one file under `benchmarks/`. The file's kind says what it can hold:

| Benchmark file | Made by | Performance | Accuracy |
|---|---|---|---|
| `...-llmperfbench.yaml` (text generation, also its coding workloads) | a replica benchmark | yes | no |
| `...-embedperfbench.yaml` (embeddings) | a replica benchmark | yes | no |
| `...-ocrperfbench.yaml` (OCR) | a replica benchmark | yes | the olmOCR-Bench score, when the run made a full pass |
| `...-decisionperfbench.yaml` (decisions) | a replica benchmark | yes | the share of correct decisions, when the run made a full pass |
| `...-agentbench-<suite>.yaml` (agentic, suites `coding` and `office`) | an agentic benchmark run outside the platform | no | the pass rate per benchmark and per task group, with the cost of a solved task |

## What the platform measures itself

- **Replica benchmarks.** The platform measures one deployed replica on its inference node and answers a benchmark file to commit to the deploy profile. Performance figures always; an accuracy figure too for the OCR and decision workloads, from the full pass after the levels. How to run one: [Measuring model performance](../guides/models-and-deployments/measuring-model-performance.md).
- **Agentic benchmarks.** The platform does not run these. The deploy profile carries their files, made by its authors: a model works as an agent on public benchmark tasks, through the API gateway like any client, with tools and files, for whole sessions. The platform reads each file, checks it against its schema, and the profile page shows, for each suite, the newest result of each benchmark.

## Two words that mean different things

- **Coding.** The coding workloads of a replica benchmark (`coding-greedy`, `coding-sampled`) measure speed on code-like text: a performance figure. The agentic suite `coding` measures whether coding tasks get solved: an accuracy figure.
- **Agentic sessions (96K).** This capacity tile says how many 96K-token sessions the GPU memory holds at once: a performance figure, not an agentic benchmark result.
