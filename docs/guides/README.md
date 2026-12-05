---
label: Guides
order: 0
description: Task-oriented how-to and step-by-step diagnostic runbooks: first steps with the platform, installing, deploying, operating, debugging common failure modes, and calling deployed models through the API gateway's inference API (endpoints, auth, request/response schemas, streaming format, error codes). System behavior and structure live under Concepts.
---

Group metadata for the docs API (`/api/docs`). The frontmatter above names
and describes this group for the Documentation UI page and the DevOps
agent's system prompt. README.md files are group metadata, not pages --
they never appear in document listings.

Every guide stands in the folder of its topic (`authentication/keycloak.md`):
the heading it is listed under on the Documentation page. A topic's folder
holds a `README.md` with the topic's `label` and its `order` among the topics.
A guide's `order` is its place among the guides of its topic. A new guide goes
into the folder of an existing topic when one fits. The topic is part of a
guide's address: `guides/<topic>/<file>`. Getting Started stands in this
folder itself and is listed before the topics.

Guides hold the detail the DevOps agent's skills point to; how both are
written, and the words they use, is in the developer document
`docs/architecture/writing-skills-and-guides.md`.

The inference API pages (the folder `inference-api/`) are written
against the API gateway source (`planes/control/api-gateway/api_gateway`) --
routes, auth, error shapes, and streaming behavior are documented as
implemented, not as upstream vendors document their own APIs. When gateway
behavior changes, update these pages.
