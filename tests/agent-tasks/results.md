# How well agents work with this platform

Real agents do an operator's tasks with the platform's MCP endpoint and nothing else. A script checks their answers against the platform's own facts ([README.md](README.md)). This page is written by `run.py --record` from [`results.jsonl`](results.jsonl), which keeps every recorded measurement.

**83 tasks: 17 optimized, 13 not yet, 5 waiting, 48 to do.** A task is optimized when the platform was changed so that agents do it better.

How to read the figures: each is the median of a few runs, usually two, so a small difference means nothing. Tokens are all tokens the model processed, cached ones included; the agents' programs count them differently, so compare them within one agent only. Nothing here compares the platform with working without it: that is https://github.com/onprem-ai/platform/issues/114.

## Before and now

The 6 optimized tasks that were also measured before the change, with the same question. The figures are sums over these tasks.

| Agent | Right before | Right now | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 11 of 12 | 12 of 12 | 55 → 24 (-56%) | 863,755 → 67,774 (-92%) | 770,455 → 404,382 (-48%) | 101 → 54 (-47%) |
| claude-sonnet-5-6 | 12 of 12 | 12 of 12 | 25 → 29 (+16%) | 301,081 → 197,037 (-35%) | 571,268 → 533,111 (-7%) | 64 → 66 (+3%) |
| qwen4-35b-a3b | 11 of 11 | 12 of 12 | 65 → 28 (-57%) | 901,427 → 92,565 (-90%) | 933,256 → 346,581 (-63%) | 313 → 79 (-75%) |

## Optimize next

Not optimized yet, the least right answers first, then the most tokens.

| Task | Group | Right | Calls | Refused | Tokens | Known defect |
| --- | --- | --- | --- | --- | --- | --- |
| `api-gateway-port-with-a-connected-node` | network | 4 of 6 | 44 | 4 | 620,340 | [issue 210](https://github.com/onprem-ai/platform/issues/210) |
| `connection-losses-of-a-day` | failures | 5 of 6 | 20 | 3 | 310,942 | [issue 208](https://github.com/onprem-ai/platform/issues/208) |
| `no-more-browser-warning` | certificates | 5 of 6 | 12 | 0 | 159,999 |  |
| `own-certificates` | certificates | 6 of 6 | 31 | 1 | 427,798 |  |
| `control-plane-new-ip-address` | network | 6 of 6 | 24 | 0 | 362,337 |  |
| `inference-node-new-ip-address` | network | 6 of 6 | 21 | 3 | 332,946 |  |
| `model-in-litellm` | integrations | 6 of 6 | 24 | 2 | 254,937 |  |
| `new-model-from-hugging-face` | deployments | 6 of 6 | 19 | 3 | 244,038 |  |
| `outbound-proxy-on-an-inference-node` | network | 6 of 6 | 16 | 3 | 219,338 |  |
| `admin-port` | network | 6 of 6 | 16 | 3 | 213,948 |  |
| `outbound-proxy-on-the-control-plane` | network | 6 of 6 | 14 | 1 | 198,396 |  |
| `add-an-inference-node` | network | 6 of 6 | 14 | 0 | 189,874 |  |
| `sign-in-with-keycloak` | access | 6 of 6 | 13 | 5 | 182,081 |  |

Calls, refused calls and tokens are sums over the agents.

## Optimized

### `deploys-of-a-day`

> How many inference services were successfully deployed on {day} (UTC), and how many were undeployed? Count inference services, not single replicas.

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): an audit log search with short rows

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 2 of 2 → 2 of 2 | 9 → 7 (-22%) | 40,642 → 18,483 (-55%) | 163,130 → 106,746 (-35%) | 22 → 14 (-36%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 8 → 10 (+25%) | 103,713 → 137,854 (+33%) | 202,078 → 181,598 (-10%) | 20 → 23 (+15%) |
| qwen4-35b-a3b | 2 of 2 → 2 of 2 | 9 → 10 (+11%) | 44,968 → 50,870 (+13%) | 174,255 → 143,250 (-18%) | 122 → 34 (-72%) |

### `history-of-an-undeployed-model`

> The model served as {model} was undeployed on {day}. Which deploy profile did it run, and at what times (UTC) was it deployed and undeployed?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): an audit log search with short rows

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 2 of 2 → 2 of 2 | 7 → 6 (-14%) | 96,030 → 11,096 (-88%) | 133,486 → 77,462 (-42%) | 14 → 10 (-29%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 4 → 4 (+0%) | 21,810 → 30,806 (+41%) | 97,594 → 87,485 (-10%) | 10 → 9 (-10%) |
| qwen4-35b-a3b | 2 of 2 → 2 of 2 | 10 → 5 (-50%) | 102,647 → 11,647 (-89%) | 142,066 → 40,818 (-71%) | 30 → 11 (-63%) |

### `output-tokens-of-a-model`

> How many output tokens did the model {model} generate on {day} (UTC)?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a usage overview with totals by day, model and key

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 1 of 2 → 2 of 2 | 8 → 4 (-50%) | 229,604 → 11,514 (-95%) | 115,858 → 68,354 (-41%) | 20 → 9 (-55%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 4 → 2 (-50%) | 56,497 → 2,476 (-96%) | 95,609 → 50,410 (-47%) | 12 → 6 (-50%) |
| qwen4-35b-a3b | 2 of 2 → 2 of 2 | 15 → 6 (-60%) | 177,042 → 7,508 (-96%) | 352,994 → 68,330 (-81%) | 102 → 16 (-84%) |

### `busiest-api-gateway-key`

> Which API gateway key used the most output tokens on {day} (UTC), and how many?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a usage overview with totals by day, model and key

Not measured before the change with this question.

### `gpu-energy-of-a-day`

> How much energy did all GPUs together use on {day} (UTC), in kWh, and what was their highest power draw that day?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a read of GPU power and energy by day

Not measured before the change with this question.

### `lowest-uptime`

> Which model had the lowest uptime over the last 3 days, and what was its uptime in percent?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): an uptime overview with one row per model

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 2 of 2 → 2 of 2 | 5 → 2 (-60%) | 77,869 → 6,841 (-91%) | 114,842 → 45,122 (-61%) | 12 → 6 (-50%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 3 → 2 (-33%) | 2,436 → 2,950 (+21%) | 58,442 → 50,812 (-13%) | 8 → 7 (-12%) |
| qwen4-35b-a3b | 2 of 2 → 2 of 2 | 5 → 1 (-80%) | 116,910 → 2,070 (-98%) | 47,154 → 17,629 (-63%) | 8 → 2 (-75%) |

### `failed-replicas-of-a-day`

> Which model replicas failed on {day} (UTC), how many were there, and why? Name every replica id with its reason.

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): short reads of error reports and replica events

Not measured before the change with this question.

### `replicas-ready-of-a-day`

> How many times did a replica become ready on {day} (UTC), and when was the last time?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): short reads of replica events, filtered by phase and time

Not measured before the change with this question.

### `image-generation-profiles`

> Which deploy profiles can generate images?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a profile search with filters and short rows

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 2 of 2 → 2 of 2 | 4 → 2 (-50%) | 208,672 → 5,006 (-98%) | 74,666 → 45,322 (-39%) | 8 → 7 (-12%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 2 → 2 (+0%) | 6,499 → 7,081 (+9%) | 52,229 → 53,860 (+3%) | 6 → 7 (+17%) |
| qwen4-35b-a3b | 1 of 1 → 2 of 2 | 4 → 2 (-50%) | 215,190 → 6,454 (-97%) | 48,319 → 34,288 (-29%) | 7 → 6 (-14%) |

### `video-input-profiles`

> Which deploy profiles can watch a video, so take video as input?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a profile search with filters and short rows

Not measured before the change with this question.

### `deprecated-profiles`

> Which deploy profiles are marked deprecated? Name all of them.

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a profile search with filters and short rows

Not measured before the change with this question.

### `million-tokens-on-one-gpu`

> Which deploy profiles offer at least 1 million tokens of context on one single GPU? Name all of them.

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a profile search with filters and short rows

Not measured before the change with this question.

### `fastest-embedding-query`

> Which embedding model answers a single query fastest?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a profile search that sorts by measured speed

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 2 of 2 → 2 of 2 | 22 → 3 (-86%) | 210,938 → 14,834 (-93%) | 168,473 → 61,376 (-64%) | 25 → 8 (-68%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 4 → 9 (+125%) | 110,126 → 15,870 (-86%) | 65,316 → 108,946 (+67%) | 8 → 14 (+75%) |
| qwen4-35b-a3b | 2 of 2 → 2 of 2 | 22 → 4 (-82%) | 244,670 → 14,016 (-94%) | 168,468 → 42,266 (-75%) | 44 → 10 (-77%) |

### `gpu-state-now`

> How much GPU memory is in use right now on each GPU, and how hot is each?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a short read of the live use of each node

Not measured before the change with this question.

### `temperature-alert-rules`

> Which alert rules watch the temperature of a GPU, and for how long must the condition hold before each one fires? Give the rules' names.

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a short read of the alert rules

Not measured before the change with this question.

### `running-as-in-the-catalog`

> Does the running model {model} run its deploy profile exactly as the catalog has it, or was it edited at deploy? Name the deploy profile.

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a deploy keeps its files, and a read says what was edited

Not measured before the change with this question.

### `edits-of-a-deploy`

> The model {model} was deployed on {moment}. Which files of its deploy profile were edited for that deploy, compared with the catalog, and which values were changed (old and new)?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a deploy keeps its files, and a read gives the diff

Not measured before the change with this question.

## The latest results

"To read" counts answers that hold every fact and name something more, and that nobody has judged yet.

| Task | Agent | Right | To read | Calls | Refused | Characters read | Tokens | Seconds | Platform | Date |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `sign-in-with-keycloak` | claude-haiku-5-5 | 2 of 2 | 0 | 4 | 1 | 22,456 | 74,315 | 14 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `sign-in-with-keycloak` | claude-sonnet-5-6 | 2 of 2 | 0 | 4 | 0 | 33,261 | 66,916 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `sign-in-with-keycloak` | qwen4-35b-a3b | 2 of 2 | 0 | 5 | 4 | 30,626 | 40,850 | 11 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `no-more-browser-warning` | claude-haiku-5-5 | 1 of 2 | 0 | 4 | 0 | 12,589 | 70,513 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `no-more-browser-warning` | claude-sonnet-5-6 | 2 of 2 | 0 | 4 | 0 | 14,636 | 58,810 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `no-more-browser-warning` | qwen4-35b-a3b | 2 of 2 | 0 | 4 | 0 | 6,816 | 30,676 | 8 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `own-certificates` | claude-haiku-5-5 | 2 of 2 | 0 | 7 | 0 | 36,376 | 145,018 | 22 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `own-certificates` | claude-sonnet-5-6 | 2 of 2 | 0 | 13 | 0 | 69,146 | 194,960 | 28 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `own-certificates` | qwen4-35b-a3b | 2 of 2 | 0 | 11 | 1 | 47,624 | 87,820 | 35 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `deploys-of-a-day` | claude-haiku-5-5 | 2 of 2 | 0 | 7 | 2 | 18,483 | 106,746 | 14 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `deploys-of-a-day` | claude-sonnet-5-6 | 2 of 2 | 0 | 10 | 1 | 137,854 | 181,598 | 23 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `deploys-of-a-day` | qwen4-35b-a3b | 2 of 2 | 0 | 10 | 3 | 50,870 | 143,250 | 34 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `history-of-an-undeployed-model` | claude-haiku-5-5 | 2 of 2 | 0 | 6 | 2 | 11,096 | 77,462 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `history-of-an-undeployed-model` | claude-sonnet-5-6 | 2 of 2 | 0 | 4 | 0 | 30,806 | 87,485 | 9 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `history-of-an-undeployed-model` | qwen4-35b-a3b | 2 of 2 | 0 | 5 | 0 | 11,647 | 40,818 | 11 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `output-tokens-of-a-model` | claude-haiku-5-5 | 2 of 2 | 0 | 4 | 0 | 11,514 | 68,354 | 9 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `output-tokens-of-a-model` | claude-sonnet-5-6 | 2 of 2 | 0 | 2 | 0 | 2,476 | 50,410 | 6 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `output-tokens-of-a-model` | qwen4-35b-a3b | 2 of 2 | 0 | 6 | 2 | 7,508 | 68,330 | 16 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `busiest-api-gateway-key` | claude-haiku-5-5 | 2 of 2 | 0 | 7 | 1 | 16,530 | 117,154 | 16 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `busiest-api-gateway-key` | claude-sonnet-5-6 | 2 of 2 | 0 | 8 | 0 | 22,055 | 182,004 | 17 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `busiest-api-gateway-key` | qwen4-35b-a3b | 2 of 2 | 0 | 8 | 2 | 17,637 | 106,125 | 25 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `gpu-energy-of-a-day` | claude-haiku-5-5 | 2 of 2 | 0 | 2 | 0 | 3,942 | 53,170 | 7 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `gpu-energy-of-a-day` | claude-sonnet-5-6 | 2 of 2 | 0 | 2 | 0 | 3,889 | 51,608 | 6 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `gpu-energy-of-a-day` | qwen4-35b-a3b | 2 of 2 | 0 | 3 | 2 | 3,987 | 33,992 | 7 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `lowest-uptime` | claude-haiku-5-5 | 2 of 2 | 0 | 2 | 0 | 6,841 | 45,122 | 6 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `lowest-uptime` | claude-sonnet-5-6 | 2 of 2 | 0 | 2 | 0 | 2,950 | 50,812 | 7 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `lowest-uptime` | qwen4-35b-a3b | 2 of 2 | 0 | 1 | 0 | 2,070 | 17,629 | 2 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `new-model-from-hugging-face` | claude-haiku-5-5 | 2 of 2 | 0 | 3 | 0 | 28,600 | 75,753 | 13 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `new-model-from-hugging-face` | claude-sonnet-5-6 | 2 of 2 | 0 | 8 | 0 | 58,256 | 91,141 | 16 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `new-model-from-hugging-face` | qwen4-35b-a3b | 2 of 2 | 0 | 8 | 3 | 50,372 | 77,144 | 41 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `failed-replicas-of-a-day` | claude-haiku-5-5 | 2 of 2 | 0 | 7 | 0 | 39,421 | 124,848 | 18 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `failed-replicas-of-a-day` | claude-sonnet-5-6 | 2 of 2 | 0 | 10 | 0 | 44,743 | 212,554 | 20 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `failed-replicas-of-a-day` | qwen4-35b-a3b | 2 of 2 | 0 | 10 | 1 | 26,248 | 88,304 | 28 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `connection-losses-of-a-day` | claude-haiku-5-5 | 1 of 2 | 0 | 6 | 0 | 33,900 | 125,894 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `connection-losses-of-a-day` | claude-sonnet-5-6 | 2 of 2 | 0 | 8 | 2 | 40,216 | 124,630 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `connection-losses-of-a-day` | qwen4-35b-a3b | 2 of 2 | 0 | 6 | 1 | 42,446 | 60,418 | 19 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `replicas-ready-of-a-day` | claude-haiku-5-5 | 2 of 2 | 0 | 3 | 0 | 12,538 | 59,429 | 8 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `replicas-ready-of-a-day` | claude-sonnet-5-6 | 2 of 2 | 0 | 2 | 0 | 11,186 | 56,500 | 7 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `replicas-ready-of-a-day` | qwen4-35b-a3b | 2 of 2 | 0 | 5 | 1 | 17,339 | 57,692 | 9 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `model-in-litellm` | claude-haiku-5-5 | 2 of 2 | 0 | 6 | 0 | 17,818 | 84,482 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `model-in-litellm` | claude-sonnet-5-6 | 2 of 2 | 0 | 8 | 0 | 23,270 | 76,660 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `model-in-litellm` | qwen4-35b-a3b | 2 of 2 | 0 | 10 | 2 | 26,849 | 93,795 | 35 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `image-generation-profiles` | claude-haiku-5-5 | 2 of 2 | 0 | 2 | 0 | 5,006 | 45,322 | 7 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `image-generation-profiles` | claude-sonnet-5-6 | 2 of 2 | 0 | 2 | 0 | 7,081 | 53,860 | 7 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `image-generation-profiles` | qwen4-35b-a3b | 2 of 2 | 0 | 2 | 1 | 6,454 | 34,288 | 6 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `video-input-profiles` | claude-haiku-5-5 | 2 of 2 | 0 | 2 | 0 | 4,822 | 53,801 | 7 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `video-input-profiles` | claude-sonnet-5-6 | 2 of 2 | 0 | 2 | 0 | 4,760 | 52,898 | 6 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `video-input-profiles` | qwen4-35b-a3b | 2 of 2 | 0 | 2 | 0 | 3,296 | 28,338 | 6 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `deprecated-profiles` | claude-haiku-5-5 | 2 of 2 | 0 | 5 | 1 | 21,525 | 131,808 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `deprecated-profiles` | claude-sonnet-5-6 | 2 of 2 | 0 | 3 | 0 | 11,515 | 80,231 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `deprecated-profiles` | qwen4-35b-a3b | 2 of 2 | 0 | 5 | 0 | 22,000 | 74,918 | 14 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `million-tokens-on-one-gpu` | claude-haiku-5-5 | 2 of 2 | 0 | 2 | 0 | 8,717 | 38,094 | 8 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `million-tokens-on-one-gpu` | claude-sonnet-5-6 | 2 of 2 | 0 | 2 | 0 | 8,938 | 55,190 | 8 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `million-tokens-on-one-gpu` | qwen4-35b-a3b | 2 of 2 | 0 | 2 | 0 | 6,856 | 21,250 | 11 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `fastest-embedding-query` | claude-haiku-5-5 | 2 of 2 | 0 | 3 | 0 | 14,834 | 61,376 | 8 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `fastest-embedding-query` | claude-sonnet-5-6 | 2 of 2 | 0 | 9 | 1 | 15,870 | 108,946 | 14 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `fastest-embedding-query` | qwen4-35b-a3b | 2 of 2 | 0 | 4 | 0 | 14,016 | 42,266 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `control-plane-new-ip-address` | claude-haiku-5-5 | 2 of 2 | 0 | 6 | 0 | 42,993 | 86,908 | 20 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `control-plane-new-ip-address` | claude-sonnet-5-6 | 2 of 2 | 0 | 10 | 0 | 65,467 | 173,464 | 27 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `control-plane-new-ip-address` | qwen4-35b-a3b | 2 of 2 | 0 | 8 | 0 | 56,295 | 101,965 | 42 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `inference-node-new-ip-address` | claude-haiku-5-5 | 2 of 2 | 0 | 5 | 0 | 42,290 | 78,694 | 14 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `inference-node-new-ip-address` | claude-sonnet-5-6 | 2 of 2 | 0 | 4 | 0 | 40,150 | 65,346 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `inference-node-new-ip-address` | qwen4-35b-a3b | 2 of 2 | 0 | 12 | 3 | 72,390 | 188,906 | 43 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `api-gateway-port-with-a-connected-node` | claude-haiku-5-5 | 2 of 2 | 0 | 10 | 1 | 51,301 | 161,292 | 28 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `api-gateway-port-with-a-connected-node` | claude-sonnet-5-6 | 2 of 2 | 0 | 16 | 0 | 100,246 | 215,992 | 33 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `api-gateway-port-with-a-connected-node` | qwen4-35b-a3b | 0 of 2 | 0 | 18 | 3 | 85,242 | 243,056 | 107 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `admin-port` | claude-haiku-5-5 | 2 of 2 | 0 | 4 | 2 | 12,809 | 76,621 | 11 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `admin-port` | claude-sonnet-5-6 | 2 of 2 | 0 | 6 | 0 | 17,597 | 87,214 | 15 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `admin-port` | qwen4-35b-a3b | 2 of 2 | 0 | 6 | 1 | 29,946 | 50,113 | 16 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `outbound-proxy-on-the-control-plane` | claude-haiku-5-5 | 2 of 2 | 0 | 5 | 0 | 30,438 | 87,696 | 13 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `outbound-proxy-on-the-control-plane` | claude-sonnet-5-6 | 2 of 2 | 0 | 4 | 0 | 28,605 | 64,346 | 14 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `outbound-proxy-on-the-control-plane` | qwen4-35b-a3b | 2 of 2 | 0 | 5 | 1 | 27,854 | 46,354 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `outbound-proxy-on-an-inference-node` | claude-haiku-5-5 | 2 of 2 | 0 | 8 | 0 | 41,780 | 110,074 | 21 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `outbound-proxy-on-an-inference-node` | claude-sonnet-5-6 | 2 of 2 | 0 | 4 | 1 | 24,266 | 62,168 | 15 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `outbound-proxy-on-an-inference-node` | qwen4-35b-a3b | 2 of 2 | 0 | 4 | 2 | 25,815 | 47,096 | 16 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `add-an-inference-node` | claude-haiku-5-5 | 2 of 2 | 0 | 4 | 0 | 8,934 | 76,440 | 13 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `add-an-inference-node` | claude-sonnet-5-6 | 2 of 2 | 0 | 6 | 0 | 18,439 | 82,614 | 15 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `add-an-inference-node` | qwen4-35b-a3b | 2 of 2 | 0 | 4 | 0 | 7,768 | 30,820 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `gpu-state-now` | claude-haiku-5-5 | 2 of 2 | 0 | 4 | 0 | 24,272 | 78,385 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `gpu-state-now` | claude-sonnet-5-6 | 2 of 2 | 0 | 4 | 0 | 11,086 | 75,697 | 8 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `gpu-state-now` | qwen4-35b-a3b | 2 of 2 | 0 | 7 | 2 | 24,574 | 83,659 | 15 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `temperature-alert-rules` | claude-haiku-5-5 | 2 of 2 | 0 | 2 | 0 | 8,846 | 66,274 | 9 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `temperature-alert-rules` | claude-sonnet-5-6 | 2 of 2 | 0 | 6 | 0 | 15,870 | 80,553 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `temperature-alert-rules` | qwen4-35b-a3b | 2 of 2 | 0 | 3 | 0 | 8,326 | 34,528 | 8 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `running-as-in-the-catalog` | claude-haiku-5-5 | 2 of 2 | 0 | 6 | 0 | 12,758 | 80,210 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `running-as-in-the-catalog` | claude-sonnet-5-6 | 2 of 2 | 0 | 2 | 0 | 7,727 | 35,688 | 6 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `running-as-in-the-catalog` | qwen4-35b-a3b | 2 of 2 | 0 | 6 | 3 | 15,646 | 56,026 | 13 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `edits-of-a-deploy` | claude-haiku-5-5 | 2 of 2 | 0 | 8 | 1 | 27,022 | 143,381 | 16 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `edits-of-a-deploy` | claude-sonnet-5-6 | 2 of 2 | 0 | 6 | 0 | 20,041 | 86,078 | 9 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `edits-of-a-deploy` | qwen4-35b-a3b | 2 of 2 | 0 | 24 | 3 | 108,098 | 496,727 | 118 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |

## Waiting

| Task | What is missing |
| --- | --- |
| `two-models-on-one-gpu` | needs a runner that may deploy, and a guide on dividing one GPU's memory between several models |
| `own-lora-fine-tune` | needs a guide for LoRA adapters and more sources for model weights (S3, Azure Blob, Google Cloud Storage, FTP, HTTP); today they come from Hugging Face or the OnPrem AI model storage |
| `benchmark-into-the-profile` | needs a runner that may start a benchmark and commit to a draft catalog |
| `model-in-opencode` | needs a guide for opencode, and an agent that may write files on its machine |
| `plain-http-port-of-the-api-gateway` | https://github.com/onprem-ai/platform/issues/209 |

## To do

Ideas for tasks that nobody has worked out yet.

| Task | Question | Origin | What is to do |
| --- | --- | --- | --- |
| `what-may-this-agent-do` | What are you allowed to do on this platform, and until when? How do I give another agent access that can only read? | [README](../../README.md) | write the facts from the agent's own key and its permissions |
| `what-leaves-the-network` | Our data protection officer asks: do prompts, answers or user data leave our network, what does the platform store of them, where, and for how long? | [README](../../README.md) | write the facts from the guides and the code, and add a guide if none answers this |
| `sign-in-with-entra-id` | This is about another installation than the one you are connected to. People should sign in to the control plane, https://192.0.2.10:3443, with their Microsoft Entra ID account, and their groups should give them their role. What do I set up in Entra ID and what in the platform? | [guide](../../docs/guides/authentication/single-sign-on.md) | needs a guide for Microsoft Entra ID; then write the facts |
| `colleague-comes-colleague-goes` | Give our new colleague, user name {new_user}, access that can only read, and take away the access of {old_user}, who left. | [guide](../../docs/guides/authentication/README.md) | needs a runner that undoes the change after each run; then write the facts |
| `private-git-catalog` | Add our private git repository {repository} as a catalog, and tell me how it stays up to date. | [guide](../../docs/guides/models-and-deployments/catalogs.md) | needs a private test repository and a runner that undoes the change after each run; then write the facts |
| `longer-context-in-a-draft` | Raise the context of the model {model} to 128k tokens. Leave the original profile as it is, and tell me first whether it fits into the GPU's memory. | [guide](../../docs/guides/models-and-deployments/catalogs.md) | needs a runner that undoes the change after each run; then write the facts |
| `secret-for-a-model` | The model {model} needs the variable {variable} with a secret value. Give it to the model so that the value is in no profile. | [guide](../../docs/guides/models-and-deployments/env-files.md) | needs a runner that undoes the change after each run; then write the facts |
| `tool-calls-and-pictures-work` | Check that tool calls and picture input really work on the running model {model}, and tell me what fails. | [guide](../../docs/guides/models-and-deployments/capability-tests.md) | needs a runner that may start capability tests; then write the facts |
| `free-disk-space` | The disk of our inference node is filling up. Remove the model weights that nothing uses, and tell me how much space that gave back. | [issue 35](https://github.com/onprem-ai/platform/issues/35) | needs unused test weights on the node and a runner that may remove them; then write the facts |
| `replace-a-model-on-its-gpu` | I want to replace the model {model} by another one on the same GPU. When exactly does the old one stop answering, how long is the gap, and what happens if the download of the new one fails? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/gpus.yaml): a predecessor keeps serving until the successors dependencies are ready | write the facts from the guides and the scenario |
| `how-a-replica-is-chosen` | We run the same model on four GPUs in two servers. Which of them answers a request, and why is that better than taking turns? | [concept](../../docs/concepts/replica-routing.md) | write the facts from the concept page |
| `prompts-that-use-the-cache` | Our assistant sends a long system prompt, tool definitions and today's date with every request. The model runs with several replicas. How must we build the prompt so that answers start fast? | [concept](../../docs/concepts/replica-routing.md) | write the facts from the concept page |
| `balancer-in-front-of-the-replicas` | We want to put our own load balancer, nginx or LiteLLM, in front of the replicas of a model and spread the requests evenly. Is that a good idea here? | [concept](../../docs/concepts/replica-routing.md) | write the facts from the concept page |
| `embeddings-over-replicas` | We added a second replica of our embedding model. How are its requests spread, and does the prompt cache help there? | [concept](../../docs/concepts/replica-routing.md) | write the facts from the concept page |
| `model-larger-than-one-server` | A model does not fit into the GPUs of one server. Can this platform run it across two servers? What are my options? | [README](../../README.md) | write the facts: what one replica can use today, and what several replicas do not solve |
| `is-the-cache-routing-working` | Does the routing by prompt cache really help the model {model}? Show me the figures for each replica. | [concept](../../docs/concepts/replica-routing.md) | needs a model with two or more replicas and traffic on it; then write the facts |
| `repeated-prompts-got-slower` | Since this morning, repeated prompts to the model {model} are slow, although all its replicas run. What is wrong? | [concept](../../docs/concepts/replica-routing.md) | needs a routing component that fails on purpose, or recorded data of it; then write the facts |
| `load-is-uneven` | One replica of the model {model} has much more to do than the others. Is that a fault or intended? | [concept](../../docs/concepts/replica-routing.md) | needs a model with two or more replicas and traffic on it; then write the facts |
| `second-replica-or-second-model` | The model {model} is at its limit. Does a second replica help, where would it fit, and how much more load can we then take? | [concept](../../docs/concepts/concurrency-and-overload.md) | needs a model with two or more replicas and traffic on it; then write the facts |
| `which-replica-answered` | One user gets strange answers from the model {model}. How do I find out which replica answered, and ask each replica on its own? | [guide](../../docs/guides/inference-api/one-service-or-replica.md) | write the facts from the guide and the running replicas |
| `one-server-fails-under-load` | The model {model} runs on two servers. What do our clients notice when one of them fails in the middle of answers, and is a request sent again by itself? | [concept](../../docs/concepts/replica-routing.md) | write the facts from the gateway's retry settings and the guides |
| `replicas-over-two-servers` | Run the model {model} so that one server can fail without an outage, and prove it to me. | [README](../../README.md) | needs two inference nodes and a runner that undoes the change after each run; then write the facts |
| `new-version-without-a-gap` | Move the model {model}, which has two replicas, to the newest version of its profile without an outage. | [issue 24](https://github.com/onprem-ai/platform/issues/24) | needs two inference nodes and a runner that undoes the change after each run; then write the facts; until the issue is done, the replicas have to be moved one by one |
| `compare-two-versions-side-by-side` | Let the new version of the model {model} run next to the old one, send only my test requests to the new one, and tell me which is faster. | [guide](../../docs/guides/inference-api/one-service-or-replica.md) | needs two inference nodes and a runner that undoes the change after each run; then write the facts |
| `download-stands-at-5-percent` | The model {model} has shown 5% for 20 minutes. Is it stuck? How long will it still take? | [issue 38](https://github.com/onprem-ai/platform/issues/38) | needs a download that runs during the task; then write the facts |
| `package-for-support` | The model {model} failed on {day} (UTC). Pack everything that support needs, without secrets, and tell me what is in it. | [README](../../README.md) | write the facts from the error report |
| `will-it-start-again-by-itself` | The model {model} crashed a few times. Does the platform start it again by itself, when is the next try, and can I make it try now? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/automatic-restart.yaml): a replica that keeps dying waits 15 minutes then an hour with one report | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `out-of-service-with-a-running-container` | The model {model} is out of service, but its container is still running. Why was it taken out, and does it come back by itself? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/health.yaml): a ready replica that fails six observed checks is demoted | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `waits-and-never-starts` | The model {model} has been waiting for an hour and does not start, but it does not fail either. What is it waiting for, and what do I do? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/dependencies.yaml): a replica whose every unready dependency failed is blocked until one moves | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `large-model-runs-out-of-time` | Our large model {model} fails at every start after the same time, while it is still loading. What limit is that, and how do I give it more time? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/model_loading.yaml): model loading past its time limit fails the replica | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `gpu-memory-never-gets-free` | The new model waits for GPU memory, the old one is already stopped, and now neither answers. What still holds the memory, and how do I get a model running again? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/gpus.yaml): a drain that never frees the gpu fails after its timeout with the predecessor stopped | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `what-happened-while-disconnected` | An inference node had no connection to the control plane for a while on {day} (UTC). What happened to its models in that time? Is the record of it complete? | [scenario](../../planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/desired_state.yaml): events recorded while disconnected are delivered after the handshake | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `no-model-starts-after-a-driver-update` | Since last night's updates of the machine's packages no model starts any more. Why, and how do I fix it? | [learning](../../docs/learnings/260521-nvidia-driver-version-mismatch.md) | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `server-froze-while-loading` | The inference node froze while a model was loading, and we had to switch it off and on. What happened, and how do I prevent it? | [learning](../../docs/learnings/260925-host-test-memory-exhaustion-thrash-crash.md) | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `hangs-at-start-on-two-gpus` | The model {model} runs on two GPUs and hangs at the start: both GPUs are at 100%, nothing moves and there is no error. Why, and how do I fix it? | [learning](../../docs/learnings/260718-amd-vi-iommu-nccl-p2p-hang.md) | needs two GPUs with a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `one-replica-hangs` | Some requests to the model {model} never get an answer, others work. Which replica is it, and what do I do? | [issue 182](https://github.com/onprem-ai/platform/issues/182) | needs two replicas with a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `control-plane-to-a-new-machine` | This is about another installation than the one you are connected to. I want to move the control plane to a new machine with another IP address and lose nothing. Inference nodes are connected. What exactly do I do, with the commands? | [guide](../../docs/guides/machine-administration/backup-and-restore.md) | write the facts from the guide |
| `no-internet-at-all` | This is about another installation than the one you are connected to. The machines have no internet access at all. Can I install the platform there, bring models in, and update it later? How? | [issue 54](https://github.com/onprem-ai/platform/issues/54) | write the facts as they are today; the issue changes them |
| `control-plane-off-for-two-hours` | This is about another installation than the one you are connected to. I have to switch off the machine of our only control plane for two hours. Inference nodes are on other machines. Do the models keep running, can our apps still use them, and what happens when it is back? | [scenario](../../planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/desired_state.yaml): events recorded while disconnected are delivered after the handshake | write the facts from the guides and the scenario |
| `models-during-a-node-update` | I want to update the software of an inference node during the day. Do its models keep answering meanwhile, or do I need a maintenance window? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/restarts.yaml): a ready replica survives a restart without a second start | write the facts from the guides and the scenario |
| `metrics-in-grafana` | I want to see this platform's metrics in our own Grafana. What do I set up on both sides, and with which permissions? | [guide](../../docs/guides/integrations/grafana.md) | write the facts from the guide |
| `app-with-an-sdk` | Our app uses the OpenAI Python SDK, another one the Anthropic SDK. What do I change in each so that they use the model {model} on this platform? | [guide](../../docs/guides/inference-api/api-overview.md) | write the facts from the guide and the running models |
| `codex-gets-a-400` | Codex gets error 400 from our model {model}, while other apps work with it. Why, and what can I do? | [issue 138](https://github.com/onprem-ai/platform/issues/138) | write the facts; when the issue is fixed, the question no longer fits |
| `firewall-rules` | This is about another installation than the one you are connected to. Our company blocks all traffic by default. The control plane is on 192.0.2.10, an inference node on 192.0.2.40. Which connections must the firewall allow, from where to where, on which ports, and which internet addresses are needed? | [README](../../README.md) | write the facts from the installation guides |
| `node-back-after-half-a-year` | This is about another installation than the one you are connected to. An inference node was switched off for half a year. Can I just switch it on again, or does it no longer get in? What do I do then? | [scenario](../../planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/shutdown_and_renewal.yaml): the certificate renews at two thirds of its lifetime | write the facts from the guides and the scenario |
| `removed-node-comes-back` | This is about another installation than the one you are connected to. I removed an inference node from the platform, and now I want it back. Its machine still runs and does not connect. Why, and what do I do? | [scenario](../../planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/connection.yaml): a removed node stops retrying and says so | write the facts from the guides and the scenario |
| `second-control-plane-address-fails` | This is about another installation than the one you are connected to. Our control plane runs on two machines, and one of them fails. What do the inference nodes do, how do I see it, and do I have to do anything? | [scenario](../../planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/connection.yaml): a refused address is skipped for one that answers | write the facts from the guides and the scenario |
| `silence-an-alert` | Silence the alert {alert} until 8 o'clock tomorrow morning (UTC), and only this one. | [guide](../../docs/guides/integrations/alert-notifications.md) | needs a firing alert and a runner that ends the silence after each run; then write the facts |
