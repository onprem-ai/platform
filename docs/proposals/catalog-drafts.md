# Catalog drafts

Status: proposed; the data structure (D2) is open.

A draft is a set of changes to a catalog that is not published yet: an agent or an
operator tries a new deploy profile, or a change to one, deploys it, measures it, and
publishes it when it works. Everyone else keeps deploying the published content
meanwhile. Drafts exist only in catalogs without an upstream; a catalog that follows
an upstream stays read-only, and its profiles are duplicated into a catalog without an
upstream to be changed.

## The model

GitHub's, for a repository you can write to: a draft is a branch, and publishing
merges it.

- **A draft is a git branch** `drafts/<name>` of the catalog's own repository on the
  catalog git server. `<name>` is lowercase letters, digits and single hyphens.
- **Creating a draft** makes the branch from the catalog's published branch.
- **Changing a draft** is `catalogs/files/commit` with the draft named: the commit goes
  to the draft's branch.
- **A draft is imported** like the published branch, so its profiles are checked,
  listed (to who asks for the draft) and deployable before they are published.
- **Publishing** fast-forwards the published branch to the draft's head, then deletes
  the draft. Refused when the published branch moved since the draft was made from it:
  the draft is updated first (a merge commit on the draft, made by the control plane,
  refused on conflict naming the files).
- **Discarding** deletes the branch and its imported content.
- A model deployed from a draft keeps running after the draft is published or
  discarded: it runs from its deployed profile snapshot.

## D2: where a draft lives in the data

The fact: "this content of a catalog, at this commit, is a draft named X, and these are
its deploy profiles and check results".

Every catalog fact is keyed by `model_catalog_id` today: the registry
(`model_catalogs`), the imported revisions (`model_catalog_revisions`), the profile
index (`model_catalog_deploy_profiles`), the stored content
(`model-catalogs/<model_catalog_id>/revisions/<revision>/`), the download requests and
the services. A draft needs its own index and its own current revision, while sharing
the catalog's repository, settings and stored content.

### Option A: a draft is a catalog row (recommended)

A draft is a row in `model_catalogs` with a new nullable column
`draft_of_model_catalog_id` (the catalog it drafts for) and `git_ref` = its branch.

- Everything already keyed by catalog works for a draft unchanged: import, index,
  revisions, check results, file routes, deploy, download, snapshots. A draft's
  profile is the pair (draft's catalog id, profile id), as any profile.
- The draft row has no repository of its own: its `catalog_git_repository` is its
  parent's. That is the one place that reads the new column.
- Publishing moves the parent's branch; discarding removes the draft row the way a
  catalog is removed (rows and stored content), and deletes the branch.
- The catalog list leaves drafts out by default and lists them under their catalog.
- Changes: one nullable column with a foreign key on `model_catalogs`; no new table,
  no new storage prefix.

### Option B: a branch column on every catalog-keyed table

`model_catalog_revisions`, `model_catalog_deploy_profiles`, the download requests and
the services gain a `git_branch` column in their keys, and the stored content a branch
level.

- Every query, route and view that names a profile by (catalog, profile) gains the
  branch; the pair becomes a triple everywhere (368 places in the backend name
  `model_catalog_id`).
- Rejected: it changes the identity of a profile across the whole system for a concept
  only drafts need, and every route would need a branch parameter.

### Option C: a separate draft table and index

A `model_catalog_drafts` table and a second profile index for drafts.

- Rejected: it is a second copy of the catalog's import, index and revision structures,
  which drift from the first. "Every fact has one home."

## What option A needs approved

- The column `model_catalogs.draft_of_model_catalog_id` (nullable, foreign key to
  `model_catalogs.model_catalog_id`, on delete cascade): set on a draft, null on a
  catalog.
- The routes: `catalogs/drafts/create`, `catalogs/drafts/publish`,
  `catalogs/drafts/discard` (a draft's list, files and commits use the existing routes
  with the draft's catalog id).
- The audit actions `model-catalog.create-draft`, `model-catalog.publish-draft`,
  `model-catalog.discard-draft`.
