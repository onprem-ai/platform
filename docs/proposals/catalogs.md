# Catalog references and hardware products

The [catalog architecture](../architecture/catalogs.md) covers the Git server,
drafts, revision storage and deployment. This proposal would make hardware
products and deploy profiles addressable by the same reference syntax.

## The catalog layout

```text
<catalog root>/
  README.md
  models/                       deploy profiles
    rtx6k/gemma-4-e4b-it-nvfp4/
      ai-deploy.yaml            the marker: this directory is one deploy profile
      compose.yaml
      ...
  hardware/                     hardware products
    nvidia/h200/
      hardware-product.yaml     the marker: this directory is one hardware product
      README.md                 facts in prose, each with its source link
      images/nvidia-h200.jpg
```

Each entry would have one marker. Reject a directory containing two
markers or nested inside another entry. Report both paths.

## References

```text
reference   = "@" catalog-id "/" path
catalog-id  = lowercase letters, digits, single hyphens; at most 64; no "/"
path        = segment *( "/" segment )    ; below the kind's directory
segment     = lowercase letters, digits, ".", "_", single hyphens
```

- `@onprem-ai/nvidia/h200` is the hardware product in `hardware/nvidia/h200/` of the
  official catalog; `@onprem-ai/rtx6k/gemma-4-e4b-it-nvfp4` is the deploy profile in
  `models/rtx6k/gemma-4-e4b-it-nvfp4/`. The kind is the field's, never the
  reference's: `hardware.gpu.product` names a hardware product, the deploy request names
  a deploy profile.
- The scope is always written. There is no short form for the official catalog: one
  thing has one spelling, in profiles, in the API and in stored records.
- YAML reserves `@` at the start of a plain value, so a reference in YAML is quoted:
  `product: "@onprem-ai/nvidia/h200"`. The parser's own error does not say so; the
  profile import catches it and answers with the quoted spelling.
- A pin, if one is ever needed in a reference, uses `#`
  (`@onprem-ai/nvidia/h200#<revision>`), never a second `@`.
- Records store the reference whole, as one string column, and every lookup is by that
  string. A page address keeps the shape git hosting sites use, with the catalog in
  place of owner/repo and the path's slashes kept: `/models/<catalog>/tree/<path>` for
  a deploy profile, `/models/<catalog>/blob/<path of a file>` for one of its files.

### Retired paths

Should every catalog carry a `catalog.yaml` listing retired paths per kind?
The import and the catalog's release check would reject a missing path
unless it was retired, and refuse reuse of a retired path. Existing records
remain readable at the pinned revision. A new deployment must select a
successor explicitly. Redirecting a hardware product could silently change
the GPU a profile requests.

## Hardware products in folders

The hardware catalog becomes the `hardware/` kind of a catalog: one directory per
product, `hardware-product.yaml` as the marker, with the entry format of
[`docs/architecture/hardware-catalog.md`](../architecture/hardware-catalog.md) minus
`hardware_product_id`, which is the reference. A product may carry a README with its
facts and their sources, and an image (`image:` names a file in its directory). The
index `hardware_products` keys by the reference and gains `image_path`; the frontend's
own image table and the node's model alias table give way to the image the control
plane resolves, as a follow-up.

## Migration and access

- Decide whether moving hardware into catalogs warrants renaming
  `model_catalogs` and the related tables, and migrating existing objects
  from `model-catalogs/` to `catalogs/`.
- For private upstreams, consider an HTTPS credential helper reading a
  token file or SSH keys with host keys pinned per catalog. Keep secrets
  out of URLs, logs and errors. Access to the control plane's own Git
  server is a separate permission.

## Direct references: kept open, not built

A reference could some day name a repository inline, for quick experiments, the way
Terraform module sources and Claude Code plugin sources do:

```text
git+https://10.0.4.12/acme/catalog.git//models/rtx6k/my-profile#3f9c2e1
```

`//` would separate the repository from the path, `#` the ref, and the leading `git+`
would never collide with `@`. Using one would register an unnamed catalog, resolve the
ref to a commit, and pin it, under the same permission. Credentials stay out of the reference.
Decide whether this convenience is worth allowing repository fetches
wherever a reference appears.
