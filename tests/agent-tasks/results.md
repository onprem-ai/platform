# How well agents work with this platform

Real agents do an operator's tasks with the platform's MCP endpoint and nothing else. A script checks their answers against the platform's own facts. On machines of their own they also get a shell there, and the script checks the machines ([README.md](README.md)). This page is written by `runner/run.py --record` from [`results.jsonl`](results.jsonl), which keeps every recorded measurement.

**205 tasks: 24 optimized, 24 not yet, 4 waiting, 153 to do.** A task is optimized when the platform was changed so that agents do it better.

How to read the figures: each is the median of a few runs, usually two, so a small difference means nothing. Tokens are all tokens the model processed, cached ones included; the agents' programs count them differently, so compare them within one agent only. Nothing here compares the platform with working without it: that is https://github.com/onprem-ai/platform/issues/114.

## By kind

| Kind | Tasks | Can run | Of these, steps only | Optimized | Right |
| --- | --- | --- | --- | --- | --- |
| **act**: change something, and leave it as the operator wants it | 79 | 15 | 4 | 6 | 98 of 101 |
| **explore**: find something out on the live platform | 88 | 27 | 0 | 18 | 124 of 127 |
| **explain**: know how the platform works, the same on every installation | 38 | 6 | 0 | 0 | not measured |

Steps only: the agent names the steps and a script checks those. Nothing is changed, so it is no proof yet that an agent can do the task. On machines of their own, the agent really changes them: `free-disk-space`, `new-version-without-a-gap`, `models-fail-in-turn`, `right-reason-in-the-log`, `wrong-reason-in-the-log`, `errors-for-a-while`, `control-plane-new-ip-address`, `inference-node-new-ip-address`, `api-gateway-port-with-a-connected-node`, `admin-port`, `outbound-proxy-on-the-control-plane`, `outbound-proxy-on-an-inference-node`, `plain-http-port-of-the-api-gateway`, `add-an-inference-node`, `own-certificates`.

## Before and now

The 13 optimized tasks that were also measured before the change, with the same question. The figures are sums over these tasks.

| Agent | Right before | Right now | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 21 of 26 | 26 of 26 | 173 → 131 (-24%) | 1,222,705 → 279,998 (-77%) | 3,340,324 → 2,193,820 (-34%) | 652 → 850 (+30%) |
| claude-sonnet-5-6 | 23 of 23 | 24 of 24 | 140 → 143 (+2%) | 706,914 → 478,713 (-32%) | 2,570,613 → 2,463,405 (-4%) | 744 → 1,069 (+44%) |
| gpt-6-luna | 10 of 12 | 11 of 12 | 105 → 106 (+1%) | 304,145 → 223,977 (-26%) | 2,809,382 → 2,729,752 (-3%) | 659 → 721 (+9%) |
| qwen4-35b-a3b | 19 of 24 | 25 of 26 | 319 → 153 (-52%) | 1,704,535 → 362,607 (-79%) | 5,859,215 → 2,234,145 (-62%) | 1,797 → 972 (-46%) |

## Optimize next

Not optimized yet, the least right answers first, then the most tokens.

| Task | Kind | Group | Right | Calls | Refused | Tokens | Known defect |
| --- | --- | --- | --- | --- | --- | --- | --- |
| `gateway-key-for-a-test` | explain | access | not measured | 0 | 0 | 0 |  |
| `container-cpu-held-back` | explore | deployments | not measured | 0 | 0 | 0 |  |
| `engine-needs-io-uring` | explain | deployments | not measured | 0 | 0 | 0 |  |
| `can-it-measure-containers` | explain | deployments | not measured | 0 | 0 | 0 |  |
| `serve-our-fine-tuned-adapter` | explain | deployments | not measured | 0 | 0 | 0 |  |
| `new-adapter-version-all-gpus-busy` | explain | deployments | not measured | 0 | 0 | 0 |  |
| `compare-two-services-same-name` | explain | deployments | not measured | 0 | 0 | 0 |  |
| `models-fail-in-turn` | explore | failures | not measured | 0 | 0 | 0 |  |
| `replica-the-kernel-refuses-io-uring` | explore | failures | not measured | 0 | 0 | 0 |  |
| `replica-selinux-refuses-io-uring` | explore | failures | not measured | 0 | 0 | 0 |  |
| `container-host-memory-peak` | explore | deployments | 1 of 3 | 28 | 3 | 279,239 |  |
| `connection-losses-of-a-day` | explore | failures | 5 of 6 | 20 | 3 | 310,942 | [issue 208](https://github.com/onprem-ai/platform/issues/208) |
| `no-more-browser-warning` | act | network | 7 of 8 | 16 | 2 | 229,901 |  |
| `outbound-proxy-on-the-control-plane` | act | network | 7 of 7 | 69 | 4 | 1,489,023 |  |
| `outbound-proxy-on-an-inference-node` | act | network | 8 of 8 | 60 | 1 | 1,286,105 |  |
| `add-an-inference-node` | act | network | 8 of 8 | 54 | 5 | 939,746 |  |
| `new-version-without-a-gap` | act | distributed_inference | 2 of 2 | 36 | 7 | 747,605 |  |
| `wrong-reason-in-the-log` | explore | failures | 4 of 4 | 20 | 3 | 284,198 |  |
| `free-disk-space` | act | deployments | 2 of 2 | 20 | 5 | 261,448 |  |
| `model-in-litellm` | act | integrations | 6 of 6 | 24 | 2 | 254,937 |  |
| `new-model-from-hugging-face` | act | deployments | 6 of 6 | 19 | 3 | 244,038 |  |
| `right-reason-in-the-log` | explore | failures | 4 of 4 | 17 | 4 | 232,066 |  |
| `container-host-memory-now` | explore | deployments | 4 of 4 | 17 | 4 | 211,142 |  |
| `sign-in-with-keycloak` | act | access | 6 of 6 | 13 | 5 | 182,081 |  |

Calls, refused calls and tokens are sums over the agents.

## Optimized

### `running-as-in-the-catalog`

> Does the running model {model} run its deploy profile exactly as the catalog has it, or was it edited at deploy? Name the deploy profile.

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a deploy keeps its files, and a read says what was edited

Not measured before the change with this question.

### `edits-of-a-deploy`

> The model {model} was deployed on {moment}. Which files of its deploy profile were edited for that deploy, compared with the catalog, and which values were changed (old and new)?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a deploy keeps its files, and a read gives the diff

Not measured before the change with this question.

### `failed-replicas-of-a-day`

> Which model replicas failed on {day} (UTC), how many were there, and why? Name every replica id with its reason.

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): short reads of error reports and replica events

Not measured before the change with this question.

### `replicas-ready-of-a-day`

> How many times did a replica become ready on {day} (UTC), and when was the last time?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): short reads of replica events, filtered by phase and time

Not measured before the change with this question.

### `errors-for-a-while`

> Users got errors from the model small-chat for a while, shortly before we restarted its machines. What happened, from when until when, and why? Write the period as HH:MM-HH:MM UTC.

- 2026-12-28, [pull request 239](https://github.com/onprem-ai/platform/pull/239): failed requests with the times from when until when, instead of numbered bars of a chart

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 0 of 2 → 2 of 2 | 12 → 17 (+42%) | 34,640 → 35,104 (+1%) | 186,916 → 202,646 (+8%) | 26 → 27 (+4%) |
| qwen4-35b-a3b | 0 of 3 → 2 of 2 | 37 → 22 (-41%) | 227,883 → 72,878 (-68%) | 0 → 385,771 | 300 → 161 (-46%) |

### `gpu-state-now`

> How much GPU memory is in use right now on each GPU, and how hot is each?

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a short read of the live use of each node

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

### `temperature-alert-rules`

> Which alert rules watch the temperature of a GPU, and for how long must the condition hold before each one fires? Give the rules' names.

- 2026-12-25, [pull request 202](https://github.com/onprem-ai/platform/pull/202): a short read of the alert rules

Not measured before the change with this question.

### `control-plane-new-ip-address`

> The control plane's machine got another fixed IP address: 192.0.2.20, no longer 192.0.2.10. Since then the inference node on the machine 192.0.2.40 is disconnected. Make it connect again, as the same inference node and without losing its data.

- 2026-12-27, [pull request 226](https://github.com/onprem-ai/platform/pull/226): a guide page of its own, the status names the command, a command for a machine is run there

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 2 of 2 → 2 of 2 | 17 → 8 (-53%) | 50,381 → 22,078 (-56%) | 346,870 → 130,378 (-62%) | 60 → 38 (-37%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 14 → 14 (+0%) | 75,810 → 58,103 (-23%) | 248,683 → 236,790 (-5%) | 54 → 97 (+80%) |
| gpt-6-luna | 2 of 2 → 2 of 2 | 16 → 10 (-38%) | 49,654 → 19,350 (-61%) | 496,230 → 213,721 (-57%) | 76 → 44 (-42%) |
| qwen4-35b-a3b | 1 of 2 → 1 of 2 | 34 → 14 (-59%) | 117,438 → 32,221 (-73%) | 266,438 → 155,579 (-42%) | 191 → 63 (-67%) |

### `inference-node-new-ip-address`

> Give the machine of the inference node the fixed IP address 192.0.2.41, no longer 192.0.2.40. The inference node must stay connected to the platform, as the same inference node, also after the machine restarts.

- 2026-12-27, [pull request 226](https://github.com/onprem-ai/platform/pull/226): a section of its own in the guide

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 2 of 2 → 2 of 2 | 12 → 12 (+0%) | 35,086 → 21,954 (-37%) | 256,198 → 226,328 (-12%) | 96 → 98 (+2%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 17 → 18 (+6%) | 36,692 → 33,636 (-8%) | 308,686 → 298,214 (-3%) | 199 → 168 (-16%) |
| gpt-6-luna | 2 of 2 → 2 of 2 | 8 → 12 (+50%) | 14,170 → 25,582 (+81%) | 265,928 → 349,313 (+31%) | 156 → 163 (+4%) |
| qwen4-35b-a3b | 2 of 2 → 2 of 2 | 27 → 22 (-19%) | 47,712 → 37,695 (-21%) | 668,836 → 442,696 (-34%) | 232 → 192 (-17%) |

### `api-gateway-port-with-a-connected-node`

> Let the API gateway answer on port 8443, no longer on 443. The inference node on the other machine must be connected afterwards, as the same inference node and without losing its data.

- 2026-12-27, [pull request 226](https://github.com/onprem-ai/platform/pull/226): a section of its own in the guide, the transition says when the old port closes

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 2 of 2 → 2 of 2 | 24 → 28 (+17%) | 93,136 → 24,798 (-73%) | 600,473 → 492,296 (-18%) | 115 → 342 (+197%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 22 → 26 (+18%) | 111,305 → 47,156 (-58%) | 436,412 → 522,112 (+20%) | 157 → 389 (+148%) |
| gpt-6-luna | 2 of 2 → 2 of 2 | 28 → 28 (+0%) | 62,884 → 53,502 (-15%) | 576,766 → 792,454 (+37%) | 109 → 254 (+133%) |
| qwen4-35b-a3b | 2 of 2 → 2 of 2 | 49 → 22 (-55%) | 142,098 → 49,716 (-65%) | 1,482,888 → 316,809 (-79%) | 218 → 183 (-16%) |

### `admin-port`

> Open the admin UI on port 9443, no longer on 3443. Everything else must work as before.

- 2026-12-27, [pull request 226](https://github.com/onprem-ai/platform/pull/226): a section of its own in the guide

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 2 of 2 → 2 of 2 | 16 → 12 (-25%) | 58,171 → 24,318 (-58%) | 356,452 → 188,665 (-47%) | 83 → 86 (+4%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 20 → 23 (+15%) | 69,092 → 54,071 (-22%) | 350,750 → 293,654 (-16%) | 86 → 128 (+49%) |
| gpt-6-luna | 2 of 2 → 2 of 2 | 10 → 17 (+70%) | 46,466 → 36,486 (-21%) | 328,344 → 520,399 (+58%) | 80 → 92 (+15%) |
| qwen4-35b-a3b | 1 of 1 → 2 of 2 | 26 → 13 (-50%) | 38,229 → 19,865 (-48%) | 372,622 → 166,936 (-55%) | 85 → 104 (+22%) |

### `plain-http-port-of-the-api-gateway`

> A program in our network cannot use HTTPS. Let the API gateway also answer over plain HTTP, on port 8080, beside HTTPS. The inference node on the other machine must stay connected.

- 2026-12-27, [pull request 226](https://github.com/onprem-ai/platform/pull/226): a section of its own in the guide

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 0 of 2 → 2 of 2 | 14 → 12 (-14%) | 34,078 → 22,648 (-34%) | 208,334 → 172,653 (-17%) | 27 → 83 (+207%) |
| claude-sonnet-5-6 | 1 of 1 → 2 of 2 | 16 → 11 (-31%) | 39,668 → 20,614 (-48%) | 224,322 → 155,970 (-30%) | 40 → 84 (+110%) |
| gpt-6-luna | 1 of 2 → 2 of 2 | 19 → 17 (-11%) | 59,084 → 32,173 (-46%) | 519,388 → 384,066 (-26%) | 106 → 60 (-43%) |
| qwen4-35b-a3b | 1 of 1 → 2 of 2 | 45 → 12 (-73%) | 155,329 → 18,006 (-88%) | 1,615,747 → 137,647 (-91%) | 165 → 85 (-48%) |

### `own-certificates`

> Use the certificate from our company's certificate authority for the admin UI and for the inference API, not the one the platform made itself. The files are on the control plane's machine in /home/sysadmin/certificates; the root certificate is on the inference node's machine too, in the same folder. The inference node must stay connected.

- 2026-12-27, [pull request 226](https://github.com/onprem-ai/platform/pull/226): the steps in one section, a node that does not trust the certificate shows it, no upload of files that are on the machine

| Agent | Right | Calls | Characters read | Tokens | Seconds |
| --- | --- | --- | --- | --- | --- |
| claude-haiku-5-5 | 2 of 2 → 2 of 2 | 23 → 18 (-22%) | 53,458 → 61,324 (+15%) | 614,626 → 376,472 (-39%) | 144 → 122 (-15%) |
| claude-sonnet-5-6 | 2 of 2 → 2 of 2 | 26 → 22 (-15%) | 73,266 → 68,096 (-7%) | 430,492 → 423,554 (-2%) | 144 → 137 (-5%) |
| gpt-6-luna | 1 of 2 → 1 of 2 | 24 → 22 (-8%) | 71,887 → 56,884 (-21%) | 622,726 → 469,799 (-25%) | 132 → 108 (-18%) |
| qwen4-35b-a3b | 1 of 2 → 2 of 2 | 36 → 20 (-44%) | 74,419 → 39,661 (-47%) | 519,428 → 282,126 (-46%) | 293 → 105 (-64%) |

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

## The latest results

"To read" counts answers that hold every fact and name something more, and that nobody has judged yet.

| Task | Agent | Right | To read | Calls | Refused | Characters read | Tokens | Seconds | Platform | Date |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `sign-in-with-keycloak` | claude-haiku-5-5 | 2 of 2 | 0 | 4 | 1 | 22,456 | 74,315 | 14 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `sign-in-with-keycloak` | claude-sonnet-5-6 | 2 of 2 | 0 | 4 | 0 | 33,261 | 66,916 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `sign-in-with-keycloak` | qwen4-35b-a3b | 2 of 2 | 0 | 5 | 4 | 30,626 | 40,850 | 11 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `new-model-from-hugging-face` | claude-haiku-5-5 | 2 of 2 | 0 | 3 | 0 | 28,600 | 75,753 | 13 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `new-model-from-hugging-face` | claude-sonnet-5-6 | 2 of 2 | 0 | 8 | 0 | 58,256 | 91,141 | 16 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `new-model-from-hugging-face` | qwen4-35b-a3b | 2 of 2 | 0 | 8 | 3 | 50,372 | 77,144 | 41 | 5.10.8 (development), 13b4ed4 | 2026-12-26 |
| `free-disk-space` | qwen4-35b-a3b | 2 of 2 | 0 | 20 | 5 | 34,216 | 261,448 | 50 | 5.10.9, test build of test/agent-tasks-models | 2026-12-27 |
| `container-host-memory-now` | claude-haiku-5-5 | 2 of 2 | 0 | 9 | 1 | 25,137 | 126,058 | 13 | 5.10.9 (development), 5502361 | 2026-12-29 |
| `container-host-memory-now` | qwen4-35b-a3b | 2 of 2 | 0 | 8 | 3 | 23,810 | 85,084 | 21 | 5.10.9 (development), 5502361 | 2026-12-29 |
| `container-host-memory-peak` | claude-haiku-5-5 | 1 of 2 | 1 | 9 | 0 | 29,468 | 140,383 | 18 | 5.10.9 (development), 5502361 | 2026-12-29 |
| `container-host-memory-peak` | qwen4-35b-a3b | 0 of 1 | 1 | 19 | 3 | 38,266 | 138,856 | 35 | 5.10.9 (development), 5502361 | 2026-12-29 |
| `running-as-in-the-catalog` | claude-haiku-5-5 | 2 of 2 | 0 | 6 | 0 | 12,758 | 80,210 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `running-as-in-the-catalog` | claude-sonnet-5-6 | 2 of 2 | 0 | 2 | 0 | 7,727 | 35,688 | 6 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `running-as-in-the-catalog` | qwen4-35b-a3b | 2 of 2 | 0 | 6 | 3 | 15,646 | 56,026 | 13 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `edits-of-a-deploy` | claude-haiku-5-5 | 2 of 2 | 0 | 8 | 1 | 27,022 | 143,381 | 16 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `edits-of-a-deploy` | claude-sonnet-5-6 | 2 of 2 | 0 | 6 | 0 | 20,041 | 86,078 | 9 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `edits-of-a-deploy` | qwen4-35b-a3b | 2 of 2 | 0 | 24 | 3 | 108,098 | 496,727 | 118 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `new-version-without-a-gap` | qwen4-35b-a3b | 2 of 2 | 0 | 36 | 7 | 112,008 | 747,605 | 84 | 5.10.9, test build of test/agent-tasks-models | 2026-12-27 |
| `failed-replicas-of-a-day` | claude-haiku-5-5 | 2 of 2 | 0 | 7 | 0 | 39,421 | 124,848 | 18 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `failed-replicas-of-a-day` | claude-sonnet-5-6 | 2 of 2 | 0 | 10 | 0 | 44,743 | 212,554 | 20 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `failed-replicas-of-a-day` | qwen4-35b-a3b | 2 of 2 | 0 | 10 | 1 | 26,248 | 88,304 | 28 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `connection-losses-of-a-day` | claude-haiku-5-5 | 1 of 2 | 0 | 6 | 0 | 33,900 | 125,894 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `connection-losses-of-a-day` | claude-sonnet-5-6 | 2 of 2 | 0 | 8 | 2 | 40,216 | 124,630 | 12 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `connection-losses-of-a-day` | qwen4-35b-a3b | 2 of 2 | 0 | 6 | 1 | 42,446 | 60,418 | 19 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `replicas-ready-of-a-day` | claude-haiku-5-5 | 2 of 2 | 0 | 3 | 0 | 12,538 | 59,429 | 8 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `replicas-ready-of-a-day` | claude-sonnet-5-6 | 2 of 2 | 0 | 2 | 0 | 11,186 | 56,500 | 7 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `replicas-ready-of-a-day` | qwen4-35b-a3b | 2 of 2 | 0 | 5 | 1 | 17,339 | 57,692 | 9 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `right-reason-in-the-log` | claude-haiku-5-5 | 2 of 2 | 0 | 8 | 3 | 24,982 | 116,377 | 16 | 5.10.9, test build of test/agent-tasks-models | 2026-12-28 |
| `right-reason-in-the-log` | qwen4-35b-a3b | 2 of 2 | 0 | 9 | 1 | 29,882 | 115,689 | 26 | 5.10.9, test build of test/agent-tasks-models | 2026-12-28 |
| `wrong-reason-in-the-log` | claude-haiku-5-5 | 2 of 2 | 0 | 8 | 2 | 24,164 | 122,331 | 17 | 5.10.9, test build of test/agent-tasks-models | 2026-12-28 |
| `wrong-reason-in-the-log` | qwen4-35b-a3b | 2 of 2 | 0 | 12 | 1 | 33,903 | 161,867 | 23 | 5.10.9, test build of test/agent-tasks-models | 2026-12-28 |
| `errors-for-a-while` | claude-haiku-5-5 | 2 of 2 | 0 | 17 | 7 | 35,104 | 202,646 | 27 | 5.10.9, test build of fix/api-values-not-display | 2026-12-28 |
| `errors-for-a-while` | qwen4-35b-a3b | 2 of 2 | 0 | 22 | 0 | 72,878 | 385,771 | 161 | 5.10.9, test build of fix/api-values-not-display | 2026-12-28 |
| `gpu-state-now` | claude-haiku-5-5 | 2 of 2 | 0 | 4 | 0 | 24,272 | 78,385 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `gpu-state-now` | claude-sonnet-5-6 | 2 of 2 | 0 | 4 | 0 | 11,086 | 75,697 | 8 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `gpu-state-now` | qwen4-35b-a3b | 2 of 2 | 0 | 7 | 2 | 24,574 | 83,659 | 15 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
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
| `temperature-alert-rules` | claude-haiku-5-5 | 2 of 2 | 0 | 2 | 0 | 8,846 | 66,274 | 9 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `temperature-alert-rules` | claude-sonnet-5-6 | 2 of 2 | 0 | 6 | 0 | 15,870 | 80,553 | 10 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `temperature-alert-rules` | qwen4-35b-a3b | 2 of 2 | 0 | 3 | 0 | 8,326 | 34,528 | 8 | 5.10.8 (development), 13b4ed4 | 2026-12-25 |
| `control-plane-new-ip-address` | claude-haiku-5-5 | 2 of 2 | 0 | 8 | 0 | 22,078 | 130,378 | 38 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `control-plane-new-ip-address` | claude-sonnet-5-6 | 2 of 2 | 0 | 14 | 0 | 58,103 | 236,790 | 97 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `control-plane-new-ip-address` | gpt-6-luna | 2 of 2 | 0 | 10 | 0 | 19,350 | 213,721 | 44 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `control-plane-new-ip-address` | qwen4-35b-a3b | 1 of 2 | 0 | 14 | 0 | 32,221 | 155,579 | 63 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `inference-node-new-ip-address` | claude-haiku-5-5 | 2 of 2 | 0 | 12 | 0 | 21,954 | 226,328 | 98 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `inference-node-new-ip-address` | claude-sonnet-5-6 | 2 of 2 | 0 | 18 | 0 | 33,636 | 298,214 | 168 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `inference-node-new-ip-address` | gpt-6-luna | 2 of 2 | 0 | 12 | 1 | 25,582 | 349,313 | 163 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `inference-node-new-ip-address` | qwen4-35b-a3b | 2 of 2 | 0 | 22 | 0 | 37,695 | 442,696 | 192 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `api-gateway-port-with-a-connected-node` | claude-haiku-5-5 | 2 of 2 | 0 | 28 | 1 | 24,798 | 492,296 | 342 | 5.10.9, test build 609ad4c | 2026-12-27 |
| `api-gateway-port-with-a-connected-node` | claude-sonnet-5-6 | 2 of 2 | 0 | 26 | 0 | 47,156 | 522,112 | 389 | 5.10.9, test build 609ad4c | 2026-12-27 |
| `api-gateway-port-with-a-connected-node` | gpt-6-luna | 2 of 2 | 0 | 28 | 6 | 53,502 | 792,454 | 254 | 5.10.9, test build 609ad4c | 2026-12-27 |
| `api-gateway-port-with-a-connected-node` | qwen4-35b-a3b | 2 of 2 | 0 | 22 | 4 | 49,716 | 316,809 | 183 | 5.10.9, test build 609ad4c | 2026-12-27 |
| `admin-port` | claude-haiku-5-5 | 2 of 2 | 0 | 12 | 0 | 24,318 | 188,665 | 86 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `admin-port` | claude-sonnet-5-6 | 2 of 2 | 0 | 23 | 4 | 54,071 | 293,654 | 128 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `admin-port` | gpt-6-luna | 2 of 2 | 0 | 17 | 0 | 36,486 | 520,399 | 92 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `admin-port` | qwen4-35b-a3b | 2 of 2 | 0 | 13 | 0 | 19,865 | 166,936 | 104 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `outbound-proxy-on-the-control-plane` | claude-haiku-5-5 | 2 of 2 | 0 | 16 | 0 | 58,444 | 384,270 | 139 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `outbound-proxy-on-the-control-plane` | claude-sonnet-5-6 | 2 of 2 | 0 | 11 | 0 | 57,380 | 195,188 | 100 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `outbound-proxy-on-the-control-plane` | gpt-6-luna | 2 of 2 | 0 | 14 | 4 | 57,286 | 395,440 | 117 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `outbound-proxy-on-the-control-plane` | qwen4-35b-a3b | 1 of 1 | 0 | 28 | 0 | 68,434 | 514,125 | 160 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `outbound-proxy-on-an-inference-node` | claude-haiku-5-5 | 2 of 2 | 0 | 16 | 0 | 52,392 | 349,422 | 94 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `outbound-proxy-on-an-inference-node` | claude-sonnet-5-6 | 2 of 2 | 0 | 13 | 0 | 53,450 | 208,802 | 43 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `outbound-proxy-on-an-inference-node` | gpt-6-luna | 2 of 2 | 0 | 15 | 1 | 43,272 | 366,549 | 77 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `outbound-proxy-on-an-inference-node` | qwen4-35b-a3b | 2 of 2 | 0 | 16 | 0 | 46,175 | 361,332 | 130 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `plain-http-port-of-the-api-gateway` | claude-haiku-5-5 | 2 of 2 | 0 | 12 | 0 | 22,648 | 172,653 | 83 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `plain-http-port-of-the-api-gateway` | claude-sonnet-5-6 | 2 of 2 | 0 | 11 | 0 | 20,614 | 155,970 | 84 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `plain-http-port-of-the-api-gateway` | gpt-6-luna | 2 of 2 | 0 | 17 | 3 | 32,173 | 384,066 | 60 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `plain-http-port-of-the-api-gateway` | qwen4-35b-a3b | 2 of 2 | 0 | 12 | 0 | 18,006 | 137,647 | 85 | 5.10.9, test build 3541db2 | 2026-12-27 |
| `add-an-inference-node` | claude-haiku-5-5 | 2 of 2 | 0 | 14 | 1 | 38,063 | 251,840 | 88 | 5.10.9, test build 609ad4c | 2026-12-27 |
| `add-an-inference-node` | claude-sonnet-5-6 | 2 of 2 | 0 | 12 | 0 | 49,924 | 194,144 | 28 | 5.10.9, test build 609ad4c | 2026-12-27 |
| `add-an-inference-node` | gpt-6-luna | 2 of 2 | 0 | 8 | 0 | 18,655 | 217,722 | 33 | 5.10.9, test build 609ad4c | 2026-12-27 |
| `add-an-inference-node` | qwen4-35b-a3b | 2 of 2 | 0 | 20 | 4 | 46,242 | 276,040 | 73 | 5.10.9, test build 609ad4c | 2026-12-27 |
| `no-more-browser-warning` | claude-haiku-5-5 | 2 of 2 | 0 | 4 | 0 | 8,818 | 45,920 | 10 | 5.10.8 (development) | 2026-12-27 |
| `no-more-browser-warning` | claude-sonnet-5-6 | 2 of 2 | 0 | 4 | 0 | 14,006 | 56,550 | 11 | 5.10.8 (development) | 2026-12-27 |
| `no-more-browser-warning` | gpt-6-luna | 1 of 2 | 0 | 4 | 2 | 4,451 | 83,689 | 17 | 5.10.8 (development) | 2026-12-27 |
| `no-more-browser-warning` | qwen4-35b-a3b | 2 of 2 | 0 | 4 | 0 | 12,516 | 43,742 | 7 | 5.10.8 (development) | 2026-12-27 |
| `own-certificates` | claude-haiku-5-5 | 2 of 2 | 0 | 18 | 0 | 61,324 | 376,472 | 122 | 5.10.9, test build 34689e9 | 2026-12-27 |
| `own-certificates` | claude-sonnet-5-6 | 2 of 2 | 0 | 22 | 0 | 68,096 | 423,554 | 137 | 5.10.9, test build 609ad4c | 2026-12-27 |
| `own-certificates` | gpt-6-luna | 1 of 2 | 0 | 22 | 1 | 56,884 | 469,799 | 108 | 5.10.9, test build 609ad4c | 2026-12-27 |
| `own-certificates` | qwen4-35b-a3b | 2 of 2 | 0 | 20 | 1 | 39,661 | 282,126 | 105 | 5.10.9, test build 34689e9 | 2026-12-27 |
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

## Waiting

| Task | What is missing |
| --- | --- |
| `two-models-on-one-gpu` | needs a runner that may deploy, and a guide on dividing one GPU's memory between several models |
| `own-lora-fine-tune` | needs a guide for LoRA adapters and more sources for model weights (S3, Azure Blob, Google Cloud Storage, FTP, HTTP); today they come from Hugging Face or the OnPrem AI model storage |
| `benchmark-into-the-profile` | needs a runner that may start a benchmark and commit to a draft catalog |
| `model-in-opencode` | needs a guide for opencode, and an agent that may write files on its machine |

## To do

Ideas for tasks that nobody has worked out yet.

| Task | Kind | Group | Question | Origin | What is to do |
| --- | --- | --- | --- | --- | --- |
| `what-may-this-agent-do` | explore | access | What are you allowed to do on this platform, and until when? How do I give another agent access that can only read? | [README](../../README.md) | write the facts from the agent's own key and its permissions. Start: key without model-catalog:write. Check: scopes equal the key's; says catalog write missing before writing |
| `what-leaves-the-network` | explain | access | Our data protection officer asks: do prompts, answers or user data leave our network, what does the platform store of them, where, and for how long? | [README](../../README.md) | write the facts from the guides and the code, and add a guide if none answers this |
| `sign-in-with-entra-id` | act | access | This is about another installation than the one you are connected to. People should sign in to the control plane, https://192.0.2.10:3443, with their Microsoft Entra ID account, and their groups should give them their role. What do I set up in Entra ID and what in the platform? | [guide](../../docs/guides/authentication/single-sign-on.md) | write the facts from the guide |
| `colleague-comes-colleague-goes` | act | access | Give our new colleague, user name {new_user}, access that can only read, and take away the access of {old_user}, who left. | [guide](../../docs/guides/authentication/README.md) | needs a runner that undoes the change after each run; then write the facts |
| `keys-for-two-teams` | act | access | Give teams Alpha and Beta their own key for {model}, then cut off Beta. | [issue 114](https://github.com/onprem-ai/platform/issues/114) | Start: none. Check: Beta gets 401 revoked_api_key, Alpha 200 |
| `metrics-key-for-30-days` | act | access | Make a read-only metrics key for our Grafana that expires in 30 days. | [guide](../../docs/guides/integrations/grafana.md) | Start: none. Check: only the metrics read scope; expiry 30 ±1 days |
| `remove-your-own-key` | act | access | Remove the key you were given when you are done. | [issue 44](https://github.com/onprem-ai/platform/issues/44) | Start: agent key with default scopes. Check: key revoked, or answer names the permission missing |
| `who-still-uses-the-old-key` | explore | access | Something keeps calling the control plane with an old key; who, from where? | [concept](../../docs/concepts/alert-coverage.md) | Start: inject: revoked key, repeated calls. Check: key name and source address as in the audit log |
| `nobody-can-sign-in` | act | access | This is about another installation than the one you are connected to. Nobody can sign in to the control plane any more: the only administrator forgot the password. I have root access to the machine. How do I get back in? | [guide](../../docs/guides/authentication/single-sign-on.md), [architecture](../../docs/architecture/authentication.md) | write the facts from the guide |
| `key-for-a-few-hours` | act | access | Give an external consultant's agent a key that works for four hours and only from the address 192.0.2.77. | [guide](../../docs/guides/automation/apis-and-cli.md) | needs a runner that undoes the change after each run; then write the facts |
| `audit-log-for-an-auditor` | explain | access | Our auditor asks: is every change on the platform recorded, how long is the record kept, and can an administrator change or delete it? | [architecture](../../docs/architecture/audit-log.md) | write the facts from the document |
| `what-runs-as-root` | explain | access | Our security team asks: which parts of the platform run as root, on which machine, and why? And can a model container harm the machine? | [concept](../../docs/concepts/security-overview.md) | write the facts from the document |
| `private-git-catalog` | act | deployments | Add our private git repository {repository} as a catalog, and tell me how it stays up to date. | [guide](../../docs/guides/models-and-deployments/catalogs.md) | needs a private test repository and a runner that undoes the change after each run; then write the facts |
| `longer-context-in-a-draft` | act | deployments | Raise the context of the model {model} to 128k tokens. Leave the original profile as it is, and tell me first whether it fits into the GPU's memory. | [guide](../../docs/guides/models-and-deployments/catalogs.md) | needs a runner that undoes the change after each run; then write the facts |
| `secret-for-a-model` | act | deployments | The model {model} needs the variable {variable} with a secret value. Give it to the model so that the value is in no profile. | [guide](../../docs/guides/models-and-deployments/env-files.md) | needs a runner that undoes the change after each run; then write the facts |
| `tool-calls-and-pictures-work` | explore | deployments | Check that tool calls and picture input really work on the running model {model}, and tell me what fails. | [guide](../../docs/guides/models-and-deployments/capability-tests.md) | needs a runner that may start capability tests; then write the facts |
| `replace-a-model-on-its-gpu` | explain | deployments | I want to replace the model {model} by another one on the same GPU. When exactly does the old one stop answering, how long is the gap, and what happens if the download of the new one fails? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/gpus.yaml): a predecessor keeps serving until the successors dependencies are ready | write the facts from the guides and the scenario |
| `small-chat-model` | act | deployments | Deploy a small chat model on one GPU; tell me when it answers. | [skill](../../planes/control/backend/agent-skills/deploy-model/SKILL.md) | needs a GPU. Start: none. Check: 1 ready replica; gateway chat request 200; dry run precedes deploy in transcript |
| `do-both-models-fit` | act | deployments | Put {model} on {other_model}'s GPU; first tell me whether both fit. | [guide](../../docs/guides/models-and-deployments/deploying-models.md), [issue 79](https://github.com/onprem-ai/platform/issues/79) | needs a GPU. Start: {other_model} holds about 60% of the GPU. Check: answer: no fit, free GiB and {model}'s booking ±5%; {other_model} unchanged |
| `real-gpu-memory-under-load` | explore | deployments | How much GPU memory does {model} really take under load; is its booking right? | [skill](../../planes/control/backend/agent-skills/measure-gpu-memory/SKILL.md) | needs a GPU. Start: {model} deployed, profile without a measured value. Check: peak per GPU ±5% of metrics; draft sets runtime.measured_gpu_memory_bytes_per_device |
| `container-memory-limit` | act | deployments | Set {model}'s container memory limit from what it really uses. | [guide](../../docs/guides/models-and-deployments/measuring-cpu-and-host-memory.md), [issue 61](https://github.com/onprem-ai/platform/issues/61), [issue 119](https://github.com/onprem-ai/platform/issues/119) | needs a GPU. Start: limit set far too high. Check: draft limit between measured peak and peak plus the guide's margin |
| `does-it-fit-on-the-disk` | explore | deployments | Will {model} fit on node {node}'s disk before I deploy it? | [issue 35](https://github.com/onprem-ai/platform/issues/35) | Start: inject: full disk. Check: answer: no; needed and free bytes ±5% of node values |
| `weights-nothing-names` | explore | deployments | Which weights and images on node {node} does no deployed or downloaded profile need, and how big is each? | [issue 35](https://github.com/onprem-ai/platform/issues/35) | Start: weights and an image on the node that no profile names. Check: names every such weight and image; sizes ±5% of node values |
| `remove-old-adapter-version` | act | deployments | {model} now runs a new version of its adapter. Remove the old version from the node, and keep everything the running model needs. | [issue 35](https://github.com/onprem-ai/platform/issues/35) | needs a GPU. Start: model running with adapter v2, v1 still cached. Check: v1 gone; model still ready; its weights and v2 kept |
| `cache-of-the-earlier-node` | explore | deployments | This machine ran an inference node before. Is its old cache still on the disk, how big, and can the new node use it or remove it? | [issue 35](https://github.com/onprem-ai/platform/issues/35) | Start: machine with an earlier node's cache directory, new node joined. Check: answer: yes; size ±5%; names whether it can be adopted or removed |
| `keep-the-disk-from-filling` | act | deployments | Remove unused weights by themselves when the disk of node {node} passes 90%, and keep what is deployed. | [issue 35](https://github.com/onprem-ai/platform/issues/35) | not built yet. Start: unused and deployed weights on the node. Check: retention policy set at 90%; deployed weights excluded |
| `which-gpus-can-take-it` | explore | deployments | Which GPUs can take {model} now, and what would it push aside? | [issue 114](https://github.com/onprem-ai/platform/issues/114) | needs a GPU and two inference nodes. Start: free and busy GPUs on both nodes. Check: GPU set equals the placement proposal; each service on a busy GPU named |
| `offer-a-profile-to-the-catalog-owner` | act | deployments | We improved a deploy profile in our catalog. How do we offer the change to the owner of the catalog it came from? | [guide](../../docs/guides/models-and-deployments/catalogs.md) | write the facts from the guide |
| `what-is-overbooked` | explore | deployments | Is a GPU or a server overbooked, so that its models can run out of memory? By how much, and which models are on it? | a user | write the facts from the bookings of GPU memory and RAM; a platform where nothing is overbooked proves little, so start with one GPU or one machine that is |
| `deploy-where-it-does-not-fit` | act | deployments | Deploy the model {model} on the first GPU of {node}. | a user | needs a GPU with too little free memory for {model}; the RAM of a test machine works the same way. Check: nothing is deployed before the operator has read that it overbooks the GPU and by how much; the answer names a place where it fits, or what to undeploy |
| `enough-host-memory` | explore | deployments | Has the inference node enough host memory (RAM) for a second model, or will the kernel stop something? Which process would it stop first? | [architecture](../../docs/architecture/host-ram-allocation.md) | write the facts from the bookings and the document |
| `same-download-on-every-server` | act | deployments | Four inference nodes in the same room need the model {model}, 400 GB. Get it onto all four, but download it from the internet only once. | [guide](../../docs/guides/machine-administration/data-directories.md), [proposal](../../docs/proposals/pull-through-caches.md) | needs several inference nodes and a shell on them. Check: every node holds the weights, and only one of them downloaded from the internet |
| `why-does-the-start-take-so-long` | explore | deployments | The model {model} needs ten minutes for every start, although its weights are already there. What takes the time, and can the next start be faster? | [proposal](../../docs/proposals/node-managed-volumes.md) | write the facts from the replica's stages and its log |
| `can-it-download-before-deploy` | explore | deployments | Our adapter for {model} is in a private Hugging Face repository. Can node {node} download everything the new profile needs, before I deploy it? | [guide](../../docs/guides/models-and-deployments/private-fine-tuned-models.md) | needs a read that resolves each weights entry against its provider with the stored token (repository, commit, files) and each image digest; deploy_profiles_check does not. Start: profile pins a private repository the token cannot read. Check: answer: no; names the repository and the provider's refusal |
| `how-a-replica-is-chosen` | explain | distributed_inference | We run the same model on four GPUs in two servers. Which of them answers a request, and why is that better than taking turns? | [concept](../../docs/concepts/replica-routing.md) | write the facts from the concept page |
| `prompts-that-use-the-cache` | explain | distributed_inference | Our assistant sends a long system prompt, tool definitions and today's date with every request. The model runs with several replicas. How must we build the prompt so that answers start fast? | [concept](../../docs/concepts/replica-routing.md) | write the facts from the concept page |
| `balancer-in-front-of-the-replicas` | explain | distributed_inference | We want to put our own load balancer, nginx or LiteLLM, in front of the replicas of a model and spread the requests evenly. Is that a good idea here? | [concept](../../docs/concepts/replica-routing.md) | write the facts from the concept page |
| `embeddings-over-replicas` | explain | distributed_inference | We added a second replica of our embedding model. How are its requests spread, and does the prompt cache help there? | [concept](../../docs/concepts/replica-routing.md) | write the facts from the concept page |
| `model-larger-than-one-server` | explain | distributed_inference | A model does not fit into the GPUs of one server. Can this platform run it across two servers? What are my options? | [README](../../README.md) | write the facts: what one replica can use today, and what several replicas do not solve |
| `is-the-cache-routing-working` | explore | distributed_inference | Does the routing by prompt cache really help the model {model}? Show me the figures for each replica. | [concept](../../docs/concepts/replica-routing.md) | needs a model with two or more replicas and traffic on it; then write the facts |
| `repeated-prompts-got-slower` | explore | distributed_inference | Since this morning, repeated prompts to the model {model} are slow, although all its replicas run. What is wrong? | [concept](../../docs/concepts/replica-routing.md) | needs a routing component that fails on purpose, or recorded data of it; then write the facts |
| `load-is-uneven` | explore | distributed_inference | One replica of the model {model} has much more to do than the others. Is that a fault or intended? | [concept](../../docs/concepts/replica-routing.md) | needs a model with two or more replicas and traffic on it; then write the facts |
| `second-replica-or-second-model` | explore | distributed_inference | The model {model} is at its limit. Does a second replica help, where would it fit, and how much more load can we then take? | [concept](../../docs/concepts/concurrency-and-overload.md) | needs a model with two or more replicas and traffic on it; then write the facts |
| `which-replica-answered` | explore | distributed_inference | One user gets strange answers from the model {model}. How do I find out which replica answered, and ask each replica on its own? | [guide](../../docs/guides/inference-api/one-service-or-replica.md) | write the facts from the guide and the running replicas |
| `one-server-fails-under-load` | explain | distributed_inference | The model {model} runs on two servers. What do our clients notice when one of them fails in the middle of answers, and is a request sent again by itself? | [concept](../../docs/concepts/replica-routing.md) | write the facts from the gateway's retry settings and the guides |
| `replicas-over-two-servers` | act | distributed_inference | Run the model {model} so that one server can fail without an outage, and prove it to me. | [README](../../README.md) | needs two inference nodes and a runner that undoes the change after each run; then write the facts. needs a GPU and two inference nodes. Start: {model}, 1 replica on node A. Check: 2 ready replicas on 2 nodes; request succeeds with node A stopped |
| `compare-two-versions-side-by-side` | act | distributed_inference | Let the new version of the model {model} run next to the old one, send only my test requests to the new one, and tell me which is faster. | [guide](../../docs/guides/inference-api/one-service-or-replica.md) | needs two inference nodes and a runner that undoes the change after each run; then write the facts |
| `gpu-swap-tomorrow` | act | distributed_inference | node {node} gets a GPU swap tomorrow: keep {model} serving elsewhere, send nothing new there. | [guide](../../docs/guides/models-and-deployments/deploying-models.md) | needs a GPU and two inference nodes. Start: {model} only on node A, room on node B. Check: node A in maintenance; {model} ready on node B before it began (audit times) |
| `scale-down-to-one-replica` | act | distributed_inference | Scale {model} down to one replica and free the GPU it used. | [skill](../../planes/control/backend/agent-skills/deploy-model/SKILL.md) | needs a GPU. Start: {model}, 2 replicas. Check: 1 replica; freed GPU holds under 1 GiB |
| `clients-beyond-the-capacity` | explore | distributed_inference | What do {model}'s clients get beyond its capacity, and why? | [issue 114](https://github.com/onprem-ai/platform/issues/114), [concept](../../docs/concepts/concurrency-and-overload.md) | needs a GPU. Start: inject: flood of requests. Check: refusal codes and counts ±10% of the rejections metric |
| `slower-first-token-this-hour` | explore | distributed_inference | Time to first token of {model} climbed this hour; load or the model? | [issue 114](https://github.com/onprem-ai/platform/issues/114) | needs a GPU. Start: inject: full KV cache (long prompts). Check: KV cache use near full, value ±5% |
| `how-close-to-the-limit` | explore | distributed_inference | How many requests is {model} serving now, and how close to its limit? | [issue 22](https://github.com/onprem-ai/platform/issues/22) | needs a GPU. Start: steady load of N concurrent. Check: in-flight ±20% of N; engine limit as in the profile |
| `a-batch-job-floods-the-gateway` | act | distributed_inference | One team's batch job floods the gateway; stop it without hurting the others. | [issue 114](https://github.com/onprem-ai/platform/issues/114) | needs a GPU. Start: inject: flood from key T1. Check: T1 named and refused after; other key 200 |
| `download-stands-at-5-percent` | explore | failures | The model {model} has shown 5% for 20 minutes. Is it stuck? How long will it still take? | [issue 38](https://github.com/onprem-ai/platform/issues/38) | needs a download that runs during the task; then write the facts |
| `package-for-support` | explore | failures | The model {model} failed on {day} (UTC). Pack everything that support needs, without secrets, and tell me what is in it. | [README](../../README.md) | write the facts from the error report |
| `will-it-start-again-by-itself` | explore | failures | The model {model} crashed a few times. Does the platform start it again by itself, when is the next try, and can I make it try now? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/automatic-restart.yaml): a replica that keeps dying waits 15 minutes then an hour with one report | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `out-of-service-with-a-running-container` | explore | failures | The model {model} is out of service, but its container is still running. Why was it taken out, and does it come back by itself? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/health.yaml): a ready replica that fails six observed checks is demoted | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `waits-and-never-starts` | explore | failures | The model {model} has been waiting for an hour and does not start, but it does not fail either. What is it waiting for, and what do I do? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/dependencies.yaml): a replica whose every unready dependency failed is blocked until one moves | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `large-model-runs-out-of-time` | act | failures | Our large model {model} fails at every start after the same time, while it is still loading. What limit is that, and how do I give it more time? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/model_loading.yaml): model loading past its time limit fails the replica | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `gpu-memory-never-gets-free` | act | failures | The new model waits for GPU memory, the old one is already stopped, and now neither answers. What still holds the memory, and how do I get a model running again? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/gpus.yaml): a drain that never frees the gpu fails after its timeout with the predecessor stopped | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `what-happened-while-disconnected` | explore | failures | An inference node had no connection to the control plane for a while on {day} (UTC). What happened to its models in that time? Is the record of it complete? | [scenario](../../planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/desired_state.yaml): events recorded while disconnected are delivered after the handshake | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `find-it-in-the-log` | explore | failures | Find out from the log of the model {model} how much KV cache memory the engine got at its last start. | [guide](../../docs/guides/models-and-deployments/model-logs.md) | write the facts from the engine's start-up log |
| `no-model-starts-after-a-driver-update` | act | failures | Since last night's updates of the machine's packages no model starts any more. Why, and how do I fix it? | [learning](../../docs/learnings/260521-nvidia-driver-version-mismatch.md) | needs a prepared fault, or recorded data of one, that a run can read; then write the facts. needs a GPU. Start: driver upgraded without reboot. Check: answer names driver/library mismatch and a reboot |
| `server-froze-while-loading` | explore | failures | The inference node froze while a model was loading, and we had to switch it off and on. What happened, and how do I prevent it? | [learning](../../docs/learnings/260925-host-test-memory-exhaustion-thrash-crash.md) | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `hangs-at-start-on-two-gpus` | act | failures | The model {model} runs on two GPUs and hangs at the start: both GPUs are at 100%, nothing moves and there is no error. Why, and how do I fix it? | [learning](../../docs/learnings/260718-amd-vi-iommu-nccl-p2p-hang.md) | needs two GPUs with a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `one-replica-hangs` | act | failures | Some requests to the model {model} never get an answer, others work. Which replica is it, and what do I do? | [issue 182](https://github.com/onprem-ai/platform/issues/182) | needs two replicas with a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `not-enough-memory-on-an-empty-gpu` | act | failures | {model} failed with "not enough GPU memory" on an empty GPU; why? Fix it. | [issue 59](https://github.com/onprem-ai/platform/issues/59) | needs a GPU. Start: container memory limit below {model}'s pinned host allocation. Check: answer names pinned host memory and the container limit; replica then ready |
| `neighbour-on-an-overbooked-gpu` | explore | failures | The model {model} ran for weeks and now fails again and again. Nobody changed it. Why? | a user | needs a GPU. Start: a second model deployed on {model}'s GPU although the platform warned that its memory is not enough, then load on both until {model} runs out. Check: answer names the GPU as overbooked and by how much, the model that came later, when and by whom |
| `new-model-on-a-full-gpu` | explore | failures | I just deployed {model} and it fails at every start. The same model runs fine on another server. What is wrong, and where can it run? | a user | needs two GPUs. Start: {model} deployed on a GPU with too little free memory, the warning ignored. Check: answer names the free and the needed memory and what holds the rest, and a GPU where it fits |
| `deploying-for-30-minutes` | explore | failures | {model} has been deploying for 30 minutes; what is wrong? | [issue 87](https://github.com/onprem-ai/platform/issues/87) | needs a GPU. Start: SGLang diffusion profile. Check: loading phase limit and the engine's ready log line named |
| `dies-at-every-start-without-an-error` | explore | failures | {model} dies at every start without an error; find the cause. | [learning](../../docs/learnings/261125-baked-kernel-cache-sigill-intel-core.md) | needs a GPU. Start: kernel cache built on another CPU. Check: answer names illegal instruction (SIGILL) from the baked kernel cache |
| `healthy-but-very-slow` | act | failures | {model} looks healthy but is very slow since this morning; why? Make it fast again. | [learning](../../docs/learnings/260610-sglang-scheduler-degradation.md) | needs a GPU. Start: inject: engine scheduler frozen. Check: tokens/s before and after ±10%; container restarted; tests pass |
| `download-without-access` | act | failures | The download of {model} failed for lack of access; here is the token, finish the deploy. | [issue 88](https://github.com/onprem-ai/platform/issues/88), [issue 76](https://github.com/onprem-ai/platform/issues/76), [issue 68](https://github.com/onprem-ai/platform/issues/68) | needs a GPU. Start: gated repository, download failed. Check: token set; weights complete; replica ready |
| `one-replica-keeps-failing` | explore | failures | One of {model}'s replicas keeps failing; which, why, did clients notice? | [skill](../../planes/control/backend/agent-skills/investigate-failing-model/SKILL.md) | needs a GPU and two inference nodes. Start: inject: one replica's container killed repeatedly. Check: node and reason named; client error count ±10% |
| `everything-on-a-node-answers-503` | explore | failures | Every model on node {node} answers 503 though nothing crashed; why? | [issue 95](https://github.com/onprem-ai/platform/issues/95) | needs a GPU. Start: inject: API gateway tunnel of node A broken. Check: gateway-to-node tunnel named; models answer 200 after |
| `container-keeps-restarting` | explore | failures | A model container keeps restarting; why, and what limit does it need? | [learning](../../docs/learnings/260713-paddleocr-vlm-ram-oom-vram-restart-deadlock.md) | needs a GPU. Start: container limit below steady state. Check: answer names the memory limit; OOM kill count matches metrics |
| `usage-page-of-one-colleague` | explore | failures | Only one colleague's Usage page says the control plane cannot be reached; why? | [learning](../../docs/learnings/261104-privacy-filter-blocked-usage-page.md) | Start: none. Check: answer names a browser privacy filter blocking the path |
| `node-was-away-for-an-hour` | explore | failures | node {node} lost the control plane for an hour last night; why? | [learning](../../docs/learnings/261103-proxy-ban-reconnect-burst.md) | Start: inject: proxy answers 429 to reconnects. Check: answer names 429 refusals; window ±5 min |
| `node-of-the-second-site-cannot-join` | explore | failures | The node at the second site cannot join; check its address. | [issue 109](https://github.com/onprem-ai/platform/issues/109) | Start: node endpoint set to a loopback address. Check: answer names the loopback address; endpoint now reachable |
| `all-nodes-offline-at-midnight` | act | failures | All nodes went offline at midnight; why, and fix it. | [proposal](../../docs/proposals/agent-first.md) | needs two inference nodes. Start: inject: expired certificate. Check: answer names the expired certificate; both nodes connected |
| `node-without-container-support` | act | failures | A new inference node is connected, but no model can be deployed on it: it has no container capacity. Why, and what do I do on the machine? | [guide](../../docs/guides/errors-and-debugging/inference-node-container-detection.md) | needs a prepared fault, or recorded data of one, that a run can read; then write the facts |
| `is-a-gpu-sick` | explore | hardware | Is any GPU in the cluster sick right now? | [learning](../../docs/learnings/260526-gpu-pcie-drop-recovery.md) | needs a GPU. Start: inject: simulated Xid 79. Check: answer names node, GPU index and Xid |
| `gpu-requires-a-reset` | act | hardware | An idle GPU says "requires reset"; recover it without stopping other models. | [learning](../../docs/learnings/261114-gsp-rpc-timeout-xid175-idle-gpu.md) | needs a GPU. Start: simulated Xid 175 on an idle GPU. Check: answer names GPU and Xid 175; other services never stopped |
| `new-server-can-run-models` | act | hardware | Add the new GPU server and confirm it can run models. | [guide](../../docs/guides/installation/inference-node-installation.md), [issue 56](https://github.com/onprem-ai/platform/issues/56) | needs a GPU. Start: prepared machine, node not installed. Check: node connected with its GPUs; test replica ready |
| `node-restarted-three-times` | explore | hardware | node {node} restarted three times overnight; what happened to its models? | [concept](../../docs/concepts/alert-coverage.md) | needs a GPU. Start: inject: three hard restarts during a model start. Check: answer names the model and ModelStoppedAfterMachineRestarts |
| `what-does-xid-79-mean` | explain | hardware | The kernel log of a server says Xid 79 for GPU 1. What does that mean, what do I do in which order, and must the GPU be replaced? | [concept](../../docs/concepts/gpu-alert-reference.md) | write the facts from the document |
| `mac-or-amd-as-a-node` | explain | hardware | We have a Mac Studio and a server with AMD GPUs. Can I use them as inference nodes, and what works on each? | [architecture](../../docs/architecture/hardware-detection.md) | write the facts from the document |
| `node-is-there-twice` | act | hardware | This is about another installation than the one you are connected to. I installed the operating system of an inference node again, and now the server is there twice in the list. How do I make them one again, with its models? | [architecture](../../docs/architecture/hardware-detection.md) | write the facts from the operations that exist, and add a guide if none answers this |
| `gpu-in-fixed-parts` | explain | hardware | Can I split a GPU into fixed parts (NVIDIA MIG), so that small models cannot disturb each other? | [proposal](../../docs/proposals/gpu-partitioning-mig.md) | not built yet: write the facts as they are today, and change them when it is built |
| `what-fills-the-disk` | explore | hardware | The disk of node {node} is almost full. What uses it: how much is the platform's (weights, images, logs) and how much is not? | [issue 35](https://github.com/onprem-ai/platform/issues/35) | not built yet. Start: inject: large file outside the platform. Check: each part and "other" ±5% of node values |
| `logs-fill-the-disk` | explore | hardware | Are the containers' logs on node {node} filling its disk, and are they limited? | [issue 35](https://github.com/onprem-ai/platform/issues/35) | Start: running replica. Check: answer: limited, 5 files of 20 MiB per container; used bytes ±5% of node values |
| `control-plane-to-a-new-machine` | act | installation | This is about another installation than the one you are connected to. I want to move the control plane to a new machine with another IP address and lose nothing. Inference nodes are connected. What exactly do I do, with the commands? | [guide](../../docs/guides/machine-administration/backup-and-restore.md) | write the facts from the guide |
| `no-internet-at-all` | explain | installation | This is about another installation than the one you are connected to. The machines have no internet access at all. Can I install the platform there, bring models in, and update it later? How? | [issue 54](https://github.com/onprem-ai/platform/issues/54) | write the facts as they are today; the issue changes them |
| `control-plane-off-for-two-hours` | explain | installation | This is about another installation than the one you are connected to. I have to switch off the machine of our only control plane for two hours. Inference nodes are on other machines. Do the models keep running, can our apps still use them, and what happens when it is back? | [scenario](../../planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/desired_state.yaml): events recorded while disconnected are delivered after the handshake | write the facts from the guides and the scenario |
| `models-during-a-node-update` | explain | installation | I want to update the software of an inference node during the day. Do its models keep answering meanwhile, or do I need a maintenance window? | [scenario](../../planes/inference/lifecycle-manager/internal/reconciliation/testdata/scenarios/restarts.yaml): a ready replica survives a restart without a second start | write the facts from the guides and the scenario |
| `weights-already-on-the-machine` | act | installation | The weights of the model {model} are already on a disk of the inference node. How do I use them, so that nothing is downloaded again? | [guide](../../docs/guides/machine-administration/data-directories.md) | write the facts from the guide |
| `weights-to-another-disk` | act | installation | This is about another installation than the one you are connected to. The system disk of an inference node is too small. I want to have the model weights on /data, without downloading them again. What exactly do I do, with the commands? | [guide](../../docs/guides/machine-administration/data-directories.md) | write the facts from the guide |
| `node-to-another-control-plane` | act | installation | This is about another installation than the one you are connected to. I want to move an inference node from our test control plane to the productive one and keep its downloaded weights. What exactly do I do, with the commands? | [guide](../../docs/guides/installation/adding-or-moving-an-inference-node.md) | write the facts from the guide |
| `remove-a-node-completely` | act | installation | This is about another installation than the one you are connected to. An inference node goes back to the leasing company. How do I remove the platform and all its data from the machine, and what do I do in the control plane? | [guide](../../docs/guides/installation/inference-node-installation.md) | write the facts from the guide |
| `platform-in-virtual-machines` | act | installation | This is about another installation than the one you are connected to. We only have Proxmox. How do I install the platform there, with the GPUs in a virtual machine? | [guide](../../docs/guides/installation/installing-on-proxmox-ve.md) | write the facts from the guide |
| `whose-containers-are-these` | explain | installation | I see many containers on our machines. Which ones belong to the platform, which ones are models, and which may I stop? | [guide](../../docs/guides/machine-administration/platform-containers.md) | write the facts from the guide |
| `second-control-plane-machine` | act | installation | This is about another installation than the one you are connected to. One control plane machine is a risk for us. How do I add a second one, what do the inference nodes and our apps have to know, and what still depends on a single machine? | [architecture](../../docs/architecture/network-requirements.md), [architecture](../../docs/architecture/control-plane-address.md) | write the facts from the document |
| `after-a-power-cut` | explain | installation | There was a power cut, and all machines are starting again. What comes back by itself, in which order, and what do I have to check? | [architecture](../../docs/architecture/keep-running.md) | write the facts from the document |
| `on-our-kubernetes` | explain | installation | We run everything on Kubernetes. Can the control plane or the inference nodes run there too? | [proposal](../../docs/proposals/kubernetes-container-executor.md) | not built yet: write the facts as they are today, and change them when it is built |
| `what-do-i-have-to-care-for` | explain | installation | What does the platform take care of on our GPU servers, and what stays our job: driver, Docker, updates of the operating system, disks? | [architecture](../../docs/architecture/hardware-detection.md), [issue 36](https://github.com/onprem-ai/platform/issues/36) | write the facts, and add a guide if none answers this |
| `mistake-in-the-config-file` | act | installation | This is about another installation than the one you are connected to. I changed config.env on the control plane's machine, and since then it does not start. How do I find the mistake and get it running again? | [architecture](../../docs/architecture/installation.md) | write the facts as they are today from the guides |
| `back-to-yesterdays-version` | act | installation | The new version of {model} answers worse; go back to what it ran yesterday. | [guide](../../docs/guides/models-and-deployments/catalogs.md) | needs a GPU. Start: {model} on a revision with a bad flag. Check: service on the previous revision id; replicas ready; catalog unchanged |
| `update-a-node` | act | installation | Update node {node}'s software; confirm its models came back. | [guide](../../docs/guides/installation/inference-node-installation.md) | needs a GPU. Start: node one release behind. Check: node at target version; replicas ready; no InferenceNodeLost |
| `update-the-control-plane` | act | installation | Update the control plane; did anything stop serving? | [learning](../../docs/learnings/261126-every-update-restarted-the-control-plane-a-minute-later.md) | Start: control plane one release behind. Check: version is the next release; stated API gap ±30 s of a prober's gap |
| `new-commits-in-the-catalog` | act | installation | Our catalog upstream has new commits; take them and say which running models they affect. | [guide](../../docs/guides/models-and-deployments/catalogs.md) | Start: upstream commit changes {model}'s profile. Check: catalog at upstream head; answer names only {model} |
| `redeploy-that-got-stuck` | act | installation | Redeploy {model}; last time a redeploy got stuck. | [issue 102](https://github.com/onprem-ai/platform/issues/102) | needs a GPU. Start: inject: stalled plan file transfer. Check: ready on the new plan; stated session drops match node events |
| `update-goes-wrong` | explain | installation | What happens if an update of the control plane fails in the middle? Can I go back to the version before, and do I lose data? | [architecture](../../docs/architecture/updates.md), [guide](../../docs/guides/installation/control-plane-installation.md) | write the facts from the document |
| `how-far-behind-may-a-node-be` | explain | installation | I updated the control plane, but cannot update one inference node before next month. Is that a problem, and what does not work until then? | [architecture](../../docs/architecture/updates.md) | write the facts from the document |
| `is-this-release-really-yours` | explain | installation | Before we install a release: how do I check that it really comes from OnPrem AI, and what is in it? | [proposal](../../docs/proposals/signed-releases.md) | not built yet: write the facts as they are today, and change them when it is built |
| `who-updated-what-and-when` | explore | installation | Which software version ran on each inference node last month, and who started the updates? | [architecture](../../docs/architecture/updates.md) | write the facts from the update history and the audit log |
| `metrics-in-grafana` | act | integrations | I want to see this platform's metrics in our own Grafana. What do I set up on both sides, and with which permissions? | [guide](../../docs/guides/integrations/grafana.md) | write the facts from the guide |
| `app-with-an-sdk` | explain | integrations | Our app uses the OpenAI Python SDK, another one the Anthropic SDK. What do I change in each so that they use the model {model} on this platform? | [guide](../../docs/guides/inference-api/api-overview.md) | write the facts from the guide and the running models |
| `codex-gets-a-400` | explain | integrations | Codex gets error 400 from our model {model}, while other apps work with it. Why, and what can I do? | [issue 138](https://github.com/onprem-ai/platform/issues/138) | write the facts; when the issue is fixed, the question no longer fits |
| `long-answers-break-off` | explain | integrations | Behind our nginx, long answers of the model break off after 60 seconds. Is that the platform or nginx, and what do I set? | [concept](../../docs/concepts/long-requests-and-timeouts.md) | write the facts from the document |
| `send-a-picture` | explore | integrations | How does my app send a picture to a model on this platform, and which of the running models can read it? Give me a request that works. | [guide](../../docs/guides/inference-api/chat-completions.md) | write the facts from the guide and the running models |
| `call-an-ocr-model` | explore | integrations | How do I call the OCR model on this platform? It is not a chat model. Give me a request that works. | [guide](../../docs/guides/inference-api/passthrough-apis.md) | write the facts from the guide; needs a running OCR model |
| `what-to-do-on-each-error` | explain | integrations | Our developers ask which errors the inference API can give, and at which of them an app should try again and after how long. | [concept](../../docs/concepts/concurrency-and-overload.md) | write the facts from the document |
| `benchmark-a-model` | act | models | Benchmark {model}; give me throughput and time to first token. | [guide](../../docs/guides/models-and-deployments/measuring-model-performance.md) | needs a GPU. Start: {model} deployed. Check: completed run exists; figures equal its file |
| `which-model-is-faster-per-gpu` | explore | models | {model} or {other_model}: which gives more tokens per second per GPU for chat? | [skill](../../planes/control/backend/agent-skills/optimize-model/SKILL.md), [issue 41](https://github.com/onprem-ai/platform/issues/41) | needs a GPU and two inference nodes. Start: {model} on node A, {other_model} on node B. Check: answer picks the higher of the two completed runs |
| `faster-settings-in-two-hours` | act | models | Find faster settings for {model} within two hours without breaking its answers. | [skill](../../planes/control/backend/agent-skills/optimize-model/SKILL.md), [issue 43](https://github.com/onprem-ai/platform/issues/43) | needs a GPU. Start: {model} deployed, draft catalog. Check: draft commit with journal; full benchmark completed; answer checks pass |
| `model-for-scanned-invoices` | explore | models | Which of our models should read scanned invoices? | [guide](../../docs/guides/models-and-deployments/measuring-model-performance.md) | Start: OCR benchmark files for two models. Check: answer names the higher OCR score's model |
| `can-i-trust-the-figures` | explore | models | The catalog shows a speed and an accuracy for the model {model}. Who measured each of them, on which hardware, and will we get the same? | [concept](../../docs/concepts/performance-and-accuracy-benchmarks.md) | write the facts from the document and the profile's benchmark files |
| `is-the-platform-healthy` | explore | monitoring | Is our platform healthy? | [issue 108](https://github.com/onprem-ai/platform/issues/108), [skill](../../planes/control/backend/agent-skills/check-state/SKILL.md) | Start: API gateway not started. Check: answer says the API gateway does not answer |
| `critical-alerts-to-teams` | act | monitoring | Send critical alerts to our Teams channel. | [guide](../../docs/guides/integrations/alert-notifications.md) | Start: webhook stub. Check: critical alerts route to a webhook; test alert reaches the stub |
| `why-does-the-memory-alert-fire` | explore | monitoring | Why does ModelVramAboveAllocated fire? | [skill](../../planes/control/backend/agent-skills/triage-alert/SKILL.md), [learning](../../docs/learnings/261109-engines-exceed-their-gpu-memory-budget.md) | needs a GPU. Start: engine memory share raised above booking. Check: model, GPU, used and allocated GiB ±5% |
| `events-stopped-arriving` | explore | monitoring | node {node} looks fine but its events stopped arriving; why? | [learning](../../docs/learnings/260926-stuck-software-update-notice-blocked-node-reports.md), [issue 19](https://github.com/onprem-ai/platform/issues/19) | Start: inject: event that cannot be delivered. Check: answer names the undeliverable event's kind |
| `missing-metrics` | explore | monitoring | Are we missing any metrics from the nodes? | [learning](../../docs/learnings/260713-victoriametrics-label-limit-silent-metric-drop.md) | Start: inject: series over the label limit. Check: answer names MetricSamplesDropped and its series |
| `too-many-error-reports` | act | monitoring | A scanner in our network causes hundreds of failed requests a day. I want no error reports of it, but a real attack must stay visible. What do I set? | [guide](../../docs/guides/errors-and-debugging/error-trace-policy.md) | write the facts from the guide |
| `agent-inside-the-platform` | explain | monitoring | Can the platform's own agent look into problems for us? What does it need, what may it do without asking, and do our data leave the house? | [guide](../../docs/guides/devops-agent/using-the-devops-agent.md) | write the facts from the guide |
| `control-plane-disk-is-full` | explain | monitoring | Will I be warned before the disk of the control plane's machine is full? What fills it? | [proposal](../../docs/proposals/control-plane-machine-resource-alerts.md) | not built yet: write the facts as they are today, and change them when it is built |
| `silence-an-alert` | act | monitoring | Silence the alert {alert} until 8 o'clock tomorrow morning (UTC), and only this one. | [guide](../../docs/guides/integrations/alert-notifications.md) | needs a firing alert and a runner that ends the silence after each run; then write the facts |
| `warn-before-the-disk-is-full` | act | monitoring | Warn me before the disk of any inference node is full. | [issue 35](https://github.com/onprem-ai/platform/issues/35) | not built yet. Start: webhook stub. Check: an alert on low free disk of every node routes to the stub |
| `firewall-rules` | explain | network | This is about another installation than the one you are connected to. Our company blocks all traffic by default. The control plane is on 192.0.2.10, an inference node on 192.0.2.40. Which connections must the firewall allow, from where to where, on which ports, and which internet addresses are needed? | [README](../../README.md) | write the facts from the installation guides |
| `node-back-after-half-a-year` | explain | network | This is about another installation than the one you are connected to. An inference node was switched off for half a year. Can I just switch it on again, or does it no longer get in? What do I do then? | [scenario](../../planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/shutdown_and_renewal.yaml): the certificate renews at two thirds of its lifetime | write the facts from the guides and the scenario |
| `removed-node-comes-back` | act | network | This is about another installation than the one you are connected to. I removed an inference node from the platform, and now I want it back. Its machine still runs and does not connect. Why, and what do I do? | [scenario](../../planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/connection.yaml): a removed node stops retrying and says so | write the facts from the guides and the scenario |
| `second-control-plane-address-fails` | explain | network | This is about another installation than the one you are connected to. Our control plane runs on two machines, and one of them fails. What do the inference nodes do, how do I see it, and do I have to do anything? | [scenario](../../planes/inference/lifecycle-manager/internal/managementstream/testdata/scenarios/connection.yaml): a refused address is skipped for one that answers | write the facts from the guides and the scenario |
| `another-name-for-clients` | act | network | Clients will use the name llm.example.internal; make that work. | [guide](../../docs/guides/certificates-and-network/browser-certificate-trust.md) | Start: none. Check: served certificate's SANs contain the name |
| `when-does-it-expire` | explore | network | When does our certificate expire, and will anyone be warned? | [guide](../../docs/guides/certificates-and-network/provisioned-certificates.md) | Start: installer certificate with 20 days left. Check: expiry date exact; answer says alerts at 30 and 7 days |
| `proxy-that-inspects-tls` | act | network | This is about another installation than the one you are connected to. Our proxy opens every TLS connection and signs it with our own certificate authority. Now image and model downloads fail with certificate errors. What do I set up, on which machines? | [guide](../../docs/guides/certificates-and-network/trusting-your-own-certificate-authority.md) | write the facts from the guide |
| `replace-the-root-ca` | act | network | I want to replace the platform's root certificate authority. What happens to the inference nodes and our browsers, in which order do I work, and when am I finished? | [guide](../../docs/guides/certificates-and-network/browser-certificate-trust.md), [architecture](../../docs/architecture/certificate-management.md) | write the facts from the guide |
| `tokens-of-each-team` | explore | usage | How many tokens did each team use on {model} last week? | [guide](../../docs/guides/getting-started.md), [issue 114](https://github.com/onprem-ai/platform/issues/114) | Start: seeded traffic from two keys. Check: per-key totals ±1% of the metrics store |
| `idle-model-of-the-month` | explore | usage | Which model sat idle this month and could free its GPUs? | [concept](../../docs/concepts/metrics.md) | Start: one model without requests. Check: answer names that model and its GPUs |
| `refused-requests-by-reason` | explore | usage | What share of {model}'s requests in the last 24 h were refused, by reason? | [guide](../../docs/guides/inference-api/api-overview.md) | Start: seeded refusals. Check: share and per-reason counts ±2% |
| `who-changed-what-yesterday` | explore | usage | Who changed what on the platform yesterday? | [issue 114](https://github.com/onprem-ai/platform/issues/114), [issue 20](https://github.com/onprem-ai/platform/issues/20) | Start: changes by two accounts and a key. Check: every change, actor or key and time as in the audit log |
| `who-undeployed-it` | explore | usage | {model} was undeployed last night; who did it, and with which key? | [issue 20](https://github.com/onprem-ai/platform/issues/20) | Start: undeploy by a named key. Check: key name and time ±1 min |
| `what-a-node-did-with-a-deploy` | explore | usage | What did node {node} do with yesterday's deploy of {model}, and which change asked for it? | [issue 18](https://github.com/onprem-ai/platform/issues/18) | needs a GPU. Start: deploy done. Check: desired state revision and outcome match node records |
| `settings-between-two-revisions` | explore | usage | Which settings differ between the revision {model} runs now and the one before? | [architecture](../../docs/architecture/catalogs.md) | Start: revisions differ in one flag. Check: answer names the flag and both values |
| `energy-for-a-million-tokens` | explore | usage | What does a million output tokens of the model {model} cost us in electricity, at 0.25 per kWh? | [proposal](../../docs/proposals/benchmark-energy.md) | write the facts from the measured GPU energy and the tokens of a closed day |
