# Documentation layout: user-facing documentation in `docs/`, one folder per topic

Status: proposed (2026-12-05). Nothing of it is built. Tracked in the issue that names
this file.

## Why

The repository holds two kinds of documentation in two distant places:

| Kind | Place | Reader |
|---|---|---|
| User-facing: guides, concepts, API reference | `planes/control/backend/docs_content/` | The people who use and run the platform. The app shows it on its Documentation page, the DevOps agent and agents on the MCP endpoint read it, and the website will publish it per release (`docs/v5.10.x/...`) |
| Developer: architecture, proposals, learnings | `docs/` | The engineers who develop the platform |

Three problems follow:

- **The user-facing documentation is hard to find.** It sits four levels deep in the
  backend's source, because the backend image copies it from its own folder. A build
  detail decides where people look for the manual.
- **The guides are one flat folder of 40 files.** The Documentation page lists them
  under topics (a `topic` line in each guide's frontmatter, pull request 30), but the
  folder does not show the topics, and a topic's name is repeated in every guide of it.
- **A documentation website builds its menu from folders.** Docusaurus, MkDocs and Hugo
  read one folder per menu section, with one file per folder for its label and order.
  A flat folder with a `topic` line per page needs custom code on the website.

## Decisions

- **D1. The user-facing documentation moves to the first level of `docs/`:**

  ```text
  docs/
    guides/          user-facing: the app and the website
      installation/
      authentication/
      ...            one folder per topic
    concepts/        user-facing
    reference/       user-facing (today `api-reference`)
    architecture/    developers only
    proposals/       developers only
    learnings/       developers only
  ```

  The developer folders stay where they are: 510 mentions of `docs/architecture/` and
  154 of `docs/proposals/` in code comments, tests and `CLAUDE.md` stay correct.

- **D2. What is published is selected by folder, by name, in one list.** The image
  build, the documentation reader and the website take `guides`, `concepts` and
  `reference`, and nothing else. A folder added to `docs/` later stays unpublished
  until it is added to that list. We do not take everything and leave folders out:
  that rule would publish a new folder by default.

- **D3. No mark per page.** A page is published because of the folder it is in. A
  developer document that should become user-facing is moved into one of the three
  folders and rewritten in operator words. We do not mark single pages as published:
  one wrong mark would put an internal page into a customer's app.

- **D4. One folder per topic, under `guides`.** A topic is a group inside a group, the
  pattern the tree has already: the folder's `README.md` holds its label and order in
  frontmatter, as each group's `README.md` does today. The `topic` line in each guide
  and the checks that keep its copies in agreement are removed. The eleven folders:
  `getting-started` (see D5), `installation`, `authentication`,
  `models-and-deployments`, `inference-api`, `integrations`, `connect-your-agent`,
  `devops-agent`, `certificates-and-network`, `machine-administration`,
  `errors-and-debugging`.

- **D5. A guide may stand in `guides/` itself, before the topics.** Getting Started
  stays `guides/getting-started.md`: a folder for one page would give it the address
  `guides/getting-started/getting-started`. `concepts` and `reference` have no topic
  folders and stay as they are.

- **D6. A page's address takes the topic.** `guides/keycloak` becomes
  `guides/authentication/keycloak`, on the Documentation page
  (`/docs/guides/authentication/keycloak`), in a skill's pointer
  (`docs:guides/authentication/keycloak.md`) and in links between documents. Addresses
  may change between releases: the website publishes the documentation per release.

- **D7. `docs/README.md` says who reads which folder,** in its first lines: `guides`,
  `concepts` and `reference` are user-facing and ship in the app and on the website;
  `architecture`, `proposals` and `learnings` are for the engineers who develop the
  platform, and are very technical. `concepts` explains how the platform behaves to
  the people who run it; `architecture` explains how it is built. A test holds that
  text to the list of D2.

- **D8. The agent skills stay beside the backend** (`planes/control/backend/agent-skills/`).
  They are instructions for the DevOps agent, not pages a person reads.

## How the backend image reaches `docs/`

The backend image is built from `planes/control/backend`, so a folder in `docs/` is
outside its build. The repository already has one rule for an image's build, in three
cases:

| The image's sources | It is built from | Examples |
|---|---|---|
| One folder | That folder | `backend`, `frontend`, `api-gateway`, `update-sidecar` |
| Several folders of this repository | The repository root, with a `Dockerfile.dockerignore` | `update-job`, `inference-node-transport-endpoint`, `machine-address-detector`, `directory-preparation` |
| A source tree outside this repository | Its own folder, plus a named build context for the foreign tree | `catalog-git` (walgit at a pinned commit) |

A named build context is used for one purpose only: source that is not ours. With the
documentation in `docs/`, the backend image has sources in several folders of this
repository, which is the second case.

- **D9. The backend image is built from the repository root,** as the four images of
  the second case are. Its `Dockerfile` copies `planes/control/backend/...` and, by
  name, `docs/guides`, `docs/concepts` and `docs/reference`. A
  `Dockerfile.dockerignore` keeps the build's input small. The places that name the
  build change with it: `release/control-plane-images.txt`, the machine end-to-end
  test's list of what decides the image's bytes, and four services in
  `planes/control/compose.yaml`.

  Rejected: a named build context for `docs/`. It keeps the backend build small, but
  it uses the third case's tool for our own source, so the rule above would have an
  exception, and every caller of the build would have to pass one more argument.

## What else changes

- **The reader** (`control_plane/docs_content.py`): its folder, the list of D2 in place
  of "every folder found", and topic folders with their `README.md`.
- **The docs API** (`/api/docs/index`, `/api/docs/content`): the index answers each
  group's topics (name, label, order) and each document's topic; the content route
  takes the topic as a parameter of its own, a plain name like `group` and `file`, so
  no parameter ever holds a path separator.
- **The Documentation page:** the address `/docs/<group>/<topic>/<page>`; the index
  draws the topics as it does today.
- **Pointers into the documentation:** about 34 files outside it, 6 agent skills
  (`docs:` pointers), 7 addresses in the frontend, the links between documents, the
  root `README.md`, `CLAUDE.md`, and one Go test in `planes/control/ctl` that reads a
  guide by path. The existing tests refuse a broken link and a broken skill pointer.
- **Files a document offers for download** (the Grafana dashboard) move with their
  document.

## Open points

- **O1. Where the reader finds the folder.** In a checkout it is `docs/` at the
  repository root; in the image it is where the `Dockerfile` copies it. Two candidates:
  the image keeps the repository's layout, so one relative path is right in both; or
  the image sets one environment variable and the checkout uses the computed path. To
  decide in the first pull request, with a cold read if a setting is added.
- **O2. `docs/security-overview.md`** is written for a customer's security review. If
  customers read it, it belongs under `concepts`.
- **O3. Two things are named architecture:** the developer folder `docs/architecture/`
  and the user page `concepts/architecture`. D7 explains the difference; a rename is
  left for later.

## The cold reads

To run before each interface changes, with only the excerpt a newcomer meets:

- the index and content routes with their new shapes (does `topic` read as a folder of
  the address, and is it clear which groups have none);
- a skill pointer `docs:guides/authentication/keycloak.md`;
- the setting of O1, if one is added.

The readings and verdicts go into the pull request that makes the change.

## Phases

1. **Move, addresses unchanged.** `docs_content/{guides,concepts,api-reference}` move
   to `docs/{guides,concepts,reference}`; the image build (D9), the reader's folder
   and list (D2), the pointers and `docs/README.md` (D7) change with it. The guides
   stay flat with their `topic` line. The only address that changes is
   `api-reference` to `reference`. All gates, with the image build gate.
2. **One folder per topic.** D4, D5 and D6: the folders, the per-folder `README.md`,
   the API, the page address, the skill pointers; the `topic` line and its checks are
   removed.

The phases are separate pull requests: the first changes the release build, the
second changes addresses. A failure in one is then not mixed with the other.

## Decisions for review

- D9: build the backend image from the repository root, or accept a named build
  context as an exception.
- D5: Getting Started outside the topic folders.
- O1 and O2.
