---
title: OpenCode
order: 23
description: Use the platform's models in the OpenCode coding agent: an API gateway key for each person, the inference API's address with /v1, the root CA, one opencode.jsonc, how to keep OpenCode from using a hosted model, and the errors OpenCode shows.
---

OpenCode is a coding agent for the terminal and the desktop. It reads the platform as an OpenAI-compatible provider and sends requests to the platform's inference API with an API gateway key, the same way as every other API client (see [API Overview](../inference-api/api-overview.md)). OpenCode runs on the developer's machine; that machine must reach the platform's inference API, by default on port 443.

No setting is needed in the platform. You need four values from it: a key, the address, the model name, and the model's context length.

This page is for OpenCode 2. `opencode --version` shows the version. OpenCode 1 has other names for the same settings.

## 1. Create an API gateway key

Open the **APIs** page. Under **API Gateway Keys**, choose **Add key**.

- **Name**: for example `opencode-laptop-1`. Lowercase letters, digits and hyphens. Give each person or machine a key of its own: you can then revoke one without stopping the others.
- The platform makes the key and shows it one time. Copy it then. It starts with `onprem-gw-`.

The **Usage** page counts requests and tokens for each API gateway key.

## 2. Get the address, the model name and the context length

- **The address**: the URL under **API address** in the **API Endpoints** table on the **APIs** page, for example `https://10.0.4.10`. When there is none, take one under **LAN addresses**. OpenCode needs it with `/v1` at the end: `https://10.0.4.10/v1`. An IP address works; no DNS name is needed.
- **The model name**: the **API Paths** table on the same page shows each deployed model with a **Copy model name** button.
- **The context length**: open the model's deploy profile from the **Models** page. **Max context** shows the number of tokens.

Choose a model that can call tools. OpenCode reads and edits files through tool calls; a model without them can only chat.

## 3. Let OpenCode trust the certificate

The inference API answers over HTTPS, with a certificate from the control plane's own root CA. OpenCode does not know that root CA, so it refuses the connection until you give it the certificate.

1. Open **[Configuration → Security → Certificates](/config/security#certificates)** and choose **Download Root CA**. The file is `onprem-ai-root-ca.crt`. Check its fingerprint as [Trusting the control plane in your browser](../certificates-and-network/browser-certificate-trust.md) says.
2. Put the file in a place where it can stay, for example `~/.config/opencode/`.
3. Give the full path to OpenCode's background service, and start the service:

```sh
opencode service set env NODE_EXTRA_CA_CERTS "$HOME/.config/opencode/onprem-ai-root-ca.crt"
opencode service start
```

OpenCode keeps this value in its own configuration. The public certificate authorities stay trusted.

`opencode --standalone` and `opencode serve` do not use the background service. Set the variable for the command itself:

```sh
NODE_EXTRA_CA_CERTS="$HOME/.config/opencode/onprem-ai-root-ca.crt" opencode --standalone
```

The variable names one file. When OpenCode already needs another private certificate authority, put both certificates in one file and name that file.

You can skip this step only when the machine trusts the certificate already: the platform presents a certificate from a public certificate authority.

## 4. Add the platform to OpenCode

Save the key in the file `~/.config/opencode/onprem-ai-key`, with nothing else in it. Let only yourself read it:

```sh
chmod 600 ~/.config/opencode/onprem-ai-key
```

Then write `~/.config/opencode/opencode.jsonc`. When the file exists, add these parts to it:

```jsonc
{
  "$schema": "https://opencode.ai/config.json",
  "model": "onprem-ai/my-model-id",
  // Only the platform's models. See "Keep your code on the platform".
  "policies": [
    { "action": "provider.use", "resource": "*", "effect": "deny" },
    { "action": "provider.use", "resource": "onprem-ai", "effect": "allow" },
  ],
  "providers": {
    "onprem-ai": {
      "name": "onprem.ai",
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": {
        "baseURL": "https://10.0.4.10/v1",
        "apiKey": "{file:~/.config/opencode/onprem-ai-key}",
      },
      "models": {
        "my-model-id": {
          "limit": { "context": 262144, "output": 32768 },
          "capabilities": { "tools": true, "input": ["text"], "output": ["text"] },
        },
      },
    },
  },
}
```

| Setting | Value |
|---|---|
| `model` | The model OpenCode starts with: `onprem-ai/` and then the model name. |
| `providers.onprem-ai` | `onprem-ai` is your choice of name. Use the same name in `model` and in `policies`. |
| `settings.baseURL` | The address with `/v1` at the end, and nothing after it. |
| `settings.apiKey` | `{file:...}` reads the key from the file, so the key is not in the configuration. |
| `models` | One entry for each model, with the model name exactly as the **APIs** page shows it. |
| `limit.context` | The **Max context** from step 2, in tokens. OpenCode shortens a long session before it reaches this limit. Without the value, OpenCode assumes 200,000 tokens. |
| `limit.output` | The most tokens for one answer. The answer counts as part of the context. |
| `capabilities.input` | `["text", "image"]` for a model that reads images. Without the setting, OpenCode assumes that every model does. |

A model that you deploy later needs an entry of its own.

## 5. Send a test request

```sh
opencode models
opencode run "Which files are in this folder?"
```

The first command lists the platform's models and no others. The second one shows the model name, a tool call, and the answer. On the platform, the **Usage** page shows the requests under the key from step 1.

In OpenCode itself, `/models` changes the model.

## Keep your code on the platform

OpenCode also knows free models that run on the internet, and it needs no key for them. When it finds no model of the platform, for example because of a mistake in the configuration, it can take one of those without asking. Your prompts and the files it reads then go to that service.

The two `provider.use` statements in step 4 prevent this. Every provider is denied, and only `onprem-ai` is allowed. The order matters: the last statement that matches decides. When no model of the platform is available, OpenCode then stops with an error.

The statements control the models only. OpenCode's web search sends its search words to a service on the internet. To turn it off, add one more statement (OpenCode 2.2.6 or later):

```jsonc
{ "action": "websearch.use", "resource": "*", "effect": "deny" }
```

To set this for every user of a machine, put `policies` in the machine-wide configuration, which users cannot override: `/etc/opencode/opencode.json` on Linux, `/Library/Application Support/opencode/opencode.json` on macOS.

## Long answers

No timeout setting is needed. OpenCode streams its requests. The platform starts a streamed answer within 2 seconds and sends a keepalive line every 15 seconds, so OpenCode does not give up on a model that thinks for a long time. A proxy or load balancer between OpenCode and the platform must allow the same times (see [Long Requests and Timeouts](../../concepts/long-requests-and-timeouts.md)).

## When OpenCode shows an error

OpenCode shows the platform's own error text.

| OpenCode shows | Cause | Next step |
|---|---|---|
| `SELF_SIGNED_CERT_IN_CHAIN` | OpenCode does not trust the platform's certificate. | Do step 3 again. `opencode service get env` shows the path that the background service uses. With `--standalone`, set the variable for the command. |
| `This API gateway requires an API gateway key` | OpenCode sent no key. A key file that does not exist counts as an empty key, without a warning. | Check the path in `{file:...}` and that the file holds the key. |
| `This API gateway key is not accepted by this API gateway`, or `This API gateway key was revoked` | The key is wrong, or it was revoked. | Compare the file with the key, or create a new key on the **APIs** page. |
| `The API gateway has no route for model ...` | No deployed model has this name. The text lists the models that are served now. | Copy the model name from the **APIs** page to `models` and `model`. |
| `The API gateway has no route for /chat/completions` | `baseURL` does not end in `/v1`. | Correct `baseURL`. |
| `No model is available for session ...` | The policy allows no provider that has a model. | Use the same provider name in `providers` and in `policies`, and list at least one model under `models`. |
| A connection error or a timeout before any answer | The machine cannot reach the inference API. | Run `curl --cacert onprem-ai-root-ca.crt https://<address>/healthz`. The answer is `{"status":"ok"}`. If not, check the address, the port (443 by default) and the firewall between the two. |
| The model describes an edit but changes no file | The model makes no tool calls. | Use a model that can call tools. |
| An error that names the context length or the number of tokens | `limit.context` or `limit.output` is larger than the model allows. | Set both from the model's **Max context**. |
| `503` | The model has no room for the request now, or no replica of it can answer. | OpenCode tries again by itself. If it stays, open the **Status** page, and see [How the Gateway Refuses Work](../../concepts/concurrency-and-overload.md). |
