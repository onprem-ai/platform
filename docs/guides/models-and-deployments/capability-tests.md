---
title: Capability tests
order: 23
description: Test what a model's API does with a fixed set of requests (tool calls under every tool_choice, streamed tool calls, pictures, clean text, embeddings), against an inference service, one replica or an endpoint outside the platform, and read the result per case.
---

A model that starts and answers "hello" can still fail its clients: a tool call that arrives as text, a `tool_choice` the engine ignores, two streamed tool calls a client merges into one. The capability tests send a fixed set of requests to a deployed model and answer pass or fail per case. They check the serving stack (the engine, its parsers, the chat template), not how clever the model is. The smoke test asks whether a model answers at all, and a benchmark how fast ([Measuring model performance](./measuring-model-performance.md)).

A newly released model often has one of these defects: its engine support, its parsers and its chat template are as new as the model. Run the tests after the first deploy of a new profile, and again after every change that can change answers: another engine image, another tool-call or reasoning parser, another chat template, another precision. A profile is ready for clients when its declared capabilities pass, or when its README names the case that fails and what a client must do about it.

## Run them

Use `inference_services_change`, operation `capability_tests_run`. Over HTTP it is `POST /api/v1/inference-services/capability-tests/run`. Name exactly one target:

| Target | Name it with | The requests go |
|---|---|---|
| An inference service | `inference_service_id` | through the API gateway by the model's name, the way a client's do. With several replicas the gateway chooses one per request. |
| One replica | `inference_service_replica_id` | through the API gateway's path to exactly that replica ([Requests to One Service or Replica](../inference-api/one-service-or-replica.md)). Use it when one replica answers differently from the others. |
| An endpoint outside the platform | `endpoint_base_url`, `endpoint_model`, and `endpoint_api_key` when it asks for one | from the control plane to that address, which ends in `/v1`. Use it to test another OpenAI-compatible API with the same set, or to compare a deployed model with the API it replaces. Name the `suites`: such an endpoint has no deploy profile. |

Four cases run at a time. A deployed model answers them next to its clients' requests. Nothing is stored and nothing is changed: the answer is the whole record, so write a failed case into the profile's journal. An endpoint's key is used for the run only.

A run of every suite takes from under a minute to several minutes with a reasoning model. Name one suite in `suites` to keep a call short.

## The suites

Without `suites`, a run against an inference service or a replica takes the suites that fit what the deploy profile declares under `model.capabilities`: `chat` and `integrity` for a model that answers in text, `tools` with `tool_use`, `vision` with `image` input, `vision-tools` with both, `embeddings` with `embedding`. Name a suite to run it whatever the profile declares.

Every chat case runs twice, streamed and not streamed: an engine parses the two with different code.

| Suite | Case | A sound answer |
|---|---|---|
| `chat` | `system_message`, `developer_message`, `plain_chat` | text, for each kind of first message |
| `tools` | `single_tool` | one structured call with the right argument |
| | `multi_tool_selection` | the one tool of three that the request needs |
| | `parallel_tool_calls` | the same tool twice in one answer, each call with its own arguments |
| | `parallel_calls_of_different_tools` | two tools in one answer, with other tools between them in the request |
| | `tool_result_roundtrip` | text built from a tool's result |
| | `no_tool_restraint` | no call for a plain question |
| | `tool_call_after_narration` | text, then a call, with no raw call syntax in the text |
| | `tool_choice_required_one_tool`, `tool_choice_required_many_tools` | a structured call under `tool_choice: "required"`, with one tool and with eight |
| | `tool_choice_named_tool` | exactly the named tool |
| | `tool_choice_none` | text and no call, with tools present |
| | `tool_loop_finalizes` | several calls with their results, then an answer in text |
| | `tool_loop_required_every_turn` | a structured call in each of three turns under `required` |
| `vision` | `color_quadrants`, `ocr_hello_42`, `landscape_scene`, `animal_scene` | what four pictures show (the test draws them) |
| `vision-tools` | `vision_tool_call`, `vision_with_tools_restraint` | a call whose arguments come from a picture; no call when text is asked for |
| `integrity` | `no_leaked_markup_in_content` | no think tags, DSML or special tokens in the text |
| | `generation_terminates` | a short question ends on its own, not at the token limit |
| | `no_degenerate_repetition` | no phrase repeated in a loop |
| | `no_confusable_substitution` | no look-alike characters where ASCII was asked for |
| | `reasoning_effort_levels_distinct` | every reasoning effort level renders its own prompt |
| `embeddings` | `basic_embedding`, `embedding_dimensions`, `embedding_consistency`, `batch_embedding` | one vector per text |

A call is sound when `tool_calls` holds it, `finish_reason` is `tool_calls`, its arguments are a JSON object, and the text holds no tool-call markup. In a streamed answer, the calls also carry the `index` 0, 1, 2 in the order they arrive: a client joins the parts of a call by that number, so an engine that sends the tool's place in the request's `tools` list makes the client merge two calls or fail.

## Read the result

Each result names its `suite`, its `case`, whether it was `streaming`, an `outcome` and a `detail` that quotes what the model answered:

- `passed`: the answer is sound.
- `failed`: the detail says what was wrong, for example `tool_calls is empty: finish_reason='stop', ... the content holds tool-call markup (dsml_token)`. A request the API gateway refused fails its case with the status and the answer's body.
- `not-applicable`: the model has nothing to test with, for example no reasoning effort levels.

A case that fails only streamed, or only not streamed, points at the engine's parser for that mode. A case of the `vision` or `integrity` suite that fails once in several runs points at the model: run it again before you change the profile.

## Every reasoning mode

A model with more than one reasoning mode is tested once per mode: an engine can parse a tool call after reasoning text differently from one without. `extra_request_fields` adds fields to every chat request of a run. For a model whose chat template takes a `thinking` switch:

```json
{"inference_service_id": "...", "suites": ["tools"], "extra_request_fields": {"chat_template_kwargs": {"thinking": false}}}
```

The field's name is the model's own: the profile's README names how its reasoning is switched.

## When a case fails

A failed case is a defect of the profile, not of the test, until a second run says otherwise.

1. Run the failed case's suite again. A case that fails every time is a defect of the serving stack; one that fails once in several runs is the model's own variation.
2. Find the part that owns the defect: the engine image (a newer one often holds the fix), the tool-call or reasoning parser named in `compose.yaml`, the chat template, or a file under `container-files/`.
3. Change one thing in a draft, redeploy, and run the suite again ([Adding a new model](./adding-a-new-model.md), "The first start").
4. Write the failed case, its detail and the fix into the profile's journal. A defect that stays is named in the profile's README, with what a client must do about it.

## When the set misses a defect

The set grows with every defect found. When a deployed model answers wrongly in a way a client depends on, and every case passes, the set has a gap:

1. Write the smallest request that shows the defect and the answer it got into the profile's journal.
2. Report the gap at [github.com/onprem-ai/platform/issues](https://github.com/onprem-ai/platform/issues): the request, the wrong answer, and what a sound answer holds. The repository is public: the issue holds no names, addresses or data of your installation. An agent opens it only when you agree.

The developers then add a case that fails on that answer, so the next model with the same defect is caught at its first deploy.
