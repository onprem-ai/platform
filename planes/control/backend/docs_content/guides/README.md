---
label: Guides
order: 0
description: Task-oriented how-to and step-by-step diagnostic runbooks: first steps with the platform, installing, deploying, operating, debugging common failure modes, and calling deployed models through the API gateway's inference API (endpoints, auth, request/response schemas, streaming format, error codes). System behavior and structure live under Concepts.
---

Group metadata for the docs API (`/api/docs`). The frontmatter above names
and describes this group for the Documentation UI page and the DevOps
agent's system prompt. README.md files are group metadata, not pages --
they never appear in document listings.

Guides hold the detail the DevOps agent's skills point to; how both are
written, and the words they use, is in `debug-guides-overview.md`.

The inference API pages (`api-overview.md`, `chat-completions.md`,
`messages-anthropic.md`, `list-models.md`, `passthrough-apis.md`) are written
against the API gateway source (`planes/control/api-gateway/api_gateway`) --
routes, auth, error shapes, and streaming behavior are documented as
implemented, not as upstream vendors document their own APIs. When gateway
behavior changes, update these pages.
