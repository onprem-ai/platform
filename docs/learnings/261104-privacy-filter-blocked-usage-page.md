# A Browser Privacy Filter Blocked the Usage Page

> **Issue:** On a customer's control plane, every card of the Usage page failed
> with "The control plane could not be reached for GET
> /api/v1/metrics/gateway/token-usage (Network Error)". Every other page worked.
> No error report existed, so support had nothing to look at.
>
> **Root Cause:** The browser blocked the requests itself. EasyPrivacy, the
> filter list that uBlock Origin, AdGuard, Brave Shields and other privacy
> filters apply, holds the rule `/api/v1/metrics`. The Usage page's routes all
> start with that path. The browser refused each request before it was sent,
> so the control plane never received it and could not report it.
>
> **Resolution:** The routes are renamed to `/api/v1/usage/...`, after
> the page. The API design rules in `CLAUDE.md` now forbid path words that
> privacy filters block. Until the change ships, the operator turns off the
> filter for the control plane's address.

**Date:** 2026-11-04
**Release:** 5.0.0
**Affected:** every browser with a privacy filter that applies EasyPrivacy
**Fix:** the routes renamed to `/api/v1/usage/...`

---

## How it showed

- Only the Usage page failed. Its four cards called
  `/api/v1/metrics/gateway/token-usage`, `.../rejections-timeline`,
  `.../passthrough-request-usage` and `/api/v1/metrics/gpu/power-usage`.
- The error was "Network Error" with no HTTP status. A blocked request and an
  unreachable server look the same to the page's script.
- The edge proxy and the control plane logged nothing for these calls. On our
  own machine the same calls answered 200 every minute.

## Why it took long to find

- Everything we could read pointed elsewhere: the same code path (frontend,
  edge, backend) works for every other page, and the control plane writes an
  error report for every failure it sees. A request it never sees leaves no
  trace on the server.
- We first suspected the network between the browser and the control plane, the
  certificate and the metrics store. None of them was involved.
- The difference was in the path text. Comparing our paths with the filter
  lists found it in a minute.

## What we do differently

- **No blockable words in paths.** A path the browser calls never holds a word
  that privacy filters block, such as `metrics`, `analytics`, `telemetry`,
  `tracking`, `stats`, `beacon`, `collect`, `pixel` or `ads`. A route is named
  after the page or the domain it serves (`usage`, not `metrics`). The rule is
  in `CLAUDE.md` (API design).
- **Check, do not guess.** Before naming a new path the browser calls, search
  the current lists for it:
  `curl -fsSL https://easylist.to/easylist/easyprivacy.txt | grep -n '<path>'`
  (and `easylist.txt`).
- **Name the likely cause.** When one request fails with no answer and other
  requests to the same control plane work, the page should say a browser
  extension may block it.
- **Report what the server cannot see.** A request that got no answer leaves
  no report on the control plane. The page should report it through a second
  request, so the operator has an id to send.
