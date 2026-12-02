# A Reverse Proxy Banned an Inference Node for One Hour

> **Issue:** A reverse proxy in front of the control plane banned the IP address
> of an inference node for one hour. During that hour, the node had no connection
> to the control plane. The proxy's operator saw a node that sent a new
> connection on `GET /inference-node/v1/connect/management` about every 2
> seconds for more than 11 hours, then 12 requests within one second.
>
> **Root Cause:** Two causes together. First, the proxy has one per-IP rate
> limit for all its sites. A browser page load on another site from the same
> office IP address used up that limit. Second, the node did not slow down when
> the proxy refused it. It sent 12 attempts in the same second and ignored the
> `429 Too Many Requests` answers. 10 refusals in 10 minutes start the proxy's
> ban (fail2ban), so the short rate limit became a one-hour ban.
>
> **Resolution:** Open. The node changes: honor
> `Retry-After`, stop a round of attempts at the first refusal, let the wait
> grow after a long outage, and check other addresses less often. The shared
> per-IP rate limit is a change in the proxy's configuration, on the customer's
> side.

**Date:** 2026-11-03 (ban at 03:32:46 UTC)
**Node observed:** not yet identified (see "Open questions")
**Path:** a customer reverse proxy (nginx with fail2ban) in front of the
inference port
**Fix:** open: the node changes under "Resolution", and the reason for the outage
reaching the control plane

---

## The failure chain

```
the node opens a new management connection about every 2 s (~30 per minute)
  -> each one counts against the proxy's shared per-IP rate limit (20 per second)
    -> a browser loads another site from the same IP: ~380 requests in 2 s
      -> the shared limit is used up; the proxy answers the node with 429
        -> the node tries its addresses one after another, with no wait between them
          -> 12 refusals in 1 second, no Retry-After honored
            -> fail2ban: more than 10 refusals in 10 minutes -> 1-hour ban
              -> the node cannot reach the control plane for 1 hour
```

Each step on its own was not a problem. The proxy had carried about 21,500 of
the node's connections without a refusal. The browser page load got through. The
ban needed both events within 12 seconds, and a node that did not slow down.

## What the evidence showed

From the proxy's logs, given by the proxy's operator:

- Since at least 16:20 UTC the day before, about 30 connections per minute on
  `/inference-node/v1/connect/management`, all successful: about 21,500 in total.
- 03:32:34 to 03:32:35 UTC: about 380 requests in 2 seconds from the same IP
  address to another site on the proxy. That site allows bursts of 1,000, so the
  page load got through. It used up the shared limit, and nginx counted 138
  excess requests against the IP address.
- 03:32:46 UTC: 12 requests on `/inference-node/v1/connect/management`, all
  answered with 429. The node's site allows bursts of only 60.
- fail2ban banned the IP address in the same second, for one hour.

From the node's code (`internal/managementstream/client.go`,
`contracts/transport/go/reconnect.go`):

- One round of attempts tries the last connected address 3 times
  (`SameEndpointRetryCount`), then every other announced address, then every
  recovery address. There is no wait between these attempts. Only the end of a
  full round waits. When all addresses go through the same proxy, one failure
  becomes a burst. This matches the 12 refusals in one second.
- `transport.Backoff` honors the `Retry-After` of a refused upgrade. The
  inference API tunnel uses it. The management stream has its own copy of the
  timing and does not read `Retry-After`.
- The wait between rounds grows from 1 s to 10 s and stays at 10 s, with full
  jitter: 5 s on average, for as long as the outage lasts.
- While connected, the node checks every other announced address on the same
  10-second schedule. Each check opens a new connection on the same path. With 2
  or 3 other addresses, this alone gives about 25 to 35 connections per minute.

## Why the design did not prevent it

The connectivity research (`261010-websocket-tunnel-pitfalls.md`, section 5.1)
decided on a refusal with `Retry-After` at the transport endpoint, to spread a
mass reconnect. The endpoint sends it. `transport.Backoff` reads it. The loop that
connects most often, the management stream, does not use `transport.Backoff`. A
policy that one loop applies and another loop copies is two policies. They drifted
apart.

The research also looked at our own endpoint as the only one that refuses. A
customer's proxy refuses too, with its own rules: per-IP limits that other sites
share, and bans that start after a count of refusals. For that proxy, a refusal
must make the node slow down. If the node retries, the refusals count up to a ban.

## Lessons

- **A refusal is a request to wait.** A 429 or 503 is the other side asking the
  node to wait. Honor `Retry-After`, and stop the round of attempts. Do not try
  the next address through the same proxy at once.
- **One reconnect policy, used by every loop.** A copy of a timing rule drifts
  from the original. The management stream uses `transport.Backoff`, like the
  other connections.
- **Count the connections the node opens when nothing is wrong.** Reachability
  checks, renewals and probes are traffic on the same path. A proxy counts them
  like any other request. Each one needs a slow, fixed schedule and a bound that a
  test asserts.
- **Count the attempts in a round, not only the wait between rounds.** A wait at
  the end of a round does not limit the rate if the round itself is a burst.

## Open questions

- Which inference node, which version, and which control plane did it connect to?
- Did the management stream drop and reconnect about every 2 seconds, or did the
  stream stay up while the address checks opened the new connections? The node's
  uptime timeline and its journal answer this.
- How many announced and recovery addresses did the node have at 03:32:46 UTC?
- Is the browser page load that started it our control plane frontend, served as a
  development build? A customer deployment serves the built frontend.
