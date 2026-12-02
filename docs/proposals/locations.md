# The Locations page

Status: proposed, 2026-11-02. Behind the `locations` beta feature.

## The problem

The Locations page (Configuration → Beta features → Locations) draws a dark world map and
nothing on it. An operator wants to see where the platform runs: where they are,
where the control plane is, where each inference node is, and whether each
inference node is connected.

The platform stores no geographic location today. The closest fact is the
inference node's observed public address (`inference_nodes.observed_public_address`),
which the node learns from the license server and reports in its snapshot.

## Decisions

1. **The map draws three kinds of markers and their connections.** A marker is a
   circle with a dot in it. One for the person using the browser, one per
   control-plane machine, one per inference node. A line joins the browser to the
   control plane, and the control plane to each inference node, the way the
   connections run. The line to an inference node is white when it is connected
   and gray when it is not (see "Line colors").
2. **A location comes from one of two sources.** IP geolocation (phase 1), or a
   location the operator sets (phase 2). The answer always names the source,
   because an IP location is a city-level estimate and must never read as exact.
3. **IP geolocation is a license server endpoint.** The control plane asks the
   license server, never anyone else. The license server is already the
   platform's one external party for downloads, entitlement and the inference
   node's public address, so this adds no new one.
4. **The control plane asks; the browser and the inference node do not.** The
   browser renders what the control plane answers. An inference node keeps
   reporting only its public address; the control plane looks it up.
5. **The read route needs `inference-nodes:read`.** It answers control-plane
   machine names and locations too; these are already readable with that
   permission (`GET /api/v1/inference-nodes/list` names the control-plane machine a
   node is connected through).

## What the platform asks the license server

The license server provides IP geolocation. The platform calls one endpoint and
relies on nothing else; how the license server finds a location is its own
business.

```
POST <DISTRIBUTION_BASE_URL>/v1/network/get-address-locations
Authorization: Bearer <license key>    when one is stored
{"addresses": ["203.0.113.7", "10.0.0.5"]}            1 to 100 addresses

200 {"address_locations": [
  {"address": "203.0.113.7",
   "location": {"latitude": 47.6973, "longitude": 8.6349,
                "city": "Schaffhausen", "country_code": "CH"},
   "no_location_reason": null},
  {"address": "10.0.0.5", "location": null, "no_location_reason": "not-public-address"}
]}
```

- One entry per address, in request order. `location` or `no_location_reason`,
  never both. `city` and `country_code` may be null.
- `no_location_reason`: `not-public-address`, `address-not-found` or
  `invalid-address`.
- Errors, each `{"code": ..., "detail": ...}`: 400 `invalid-request`,
  401 `license-key-refused`, 429 `rate-limited` with `Retry-After`,
  503 `geolocation-unavailable`.
- An answer is valid for 7 days.

## On the platform

### Where the facts are stored (extending tables that exist)

The location of a machine belongs to the row that owns the machine.

On `inference_nodes` and `control_plane_nodes`, the same set of columns:

| Column | Type | Meaning |
|---|---|---|
| `ip_location_address` | `String(64)` NULL | The address the IP location was looked up for. |
| `ip_location_latitude`, `ip_location_longitude` | `Double` NULL | From the license server. Both or neither. |
| `ip_location_city` | `String(255)` NULL | |
| `ip_location_country_code` | `String(2)` NULL | |
| `ip_location_looked_up_at` | timestamp NULL | When the license server answered. |
| `ip_location_unavailable_reason` | `Text` NULL | Operator words: why there is none. Cropped, never refused. |
| `ip_location_error_report_id` | `String(64)` NULL | The report a failed lookup wrote. |
| `location_mode` | `String(16)` NOT NULL, `automatic` | `automatic` or `manual`, check constraint. |
| `manual_location_latitude`, `manual_location_longitude` | `Double` NULL | Phase 2. Set only when `manual`, check constraint. |

`location_mode` follows `control_plane_nodes.control_plane_address_mode`: the
same words, and the same check that `automatic` stores no manual value.

**Which address a machine is looked up by:**

- An inference node: its `observed_public_address`, which already exists.
- A control-plane machine: it has no public address today. The control plane asks
  the license server's existing `GET /v1/network/get-source-address` (the
  endpoint inference nodes already use) at start and every 15 minutes, and
  stores the answer on its `control_plane_nodes` row as
  `observed_public_address` and `observed_public_address_observed_at`, the same
  two columns `inference_nodes` has. The fact and its name are the same on both
  machines.
- The requester: the request's source address, read where the audit log reads
  it (`request.client.host`, which uvicorn takes from the edge's
  `X-Forwarded-For`; `source_address_of` for an MCP tool call). The address
  itself is already recorded wherever the platform records a requester: the audit
  log's `client_ip` and error reports. Its location is never stored: it is looked
  up when the page asks, and the answer is kept in the control-plane backend
  instance's memory for one hour. Losing it costs one more lookup.

**When a lookup runs:** a reconciler on every control-plane backend instance
looks up the rows whose `observed_public_address` differs from
`ip_location_address`, or whose answer is older than 7 days, in batches of up to
100. Two instances that look up the same row write the same answer; the write is
guarded by the address it was for, so a stale answer never replaces a newer one.

### Failures

Every lookup that fails is a failure the system retries on its own and a person
can see, so it follows the error rules:

- Air-gapped, or the license server unreachable: `ip_location_unavailable_reason`
  says so with the next step ("The control plane cannot reach the license
  server, so locations come from IP addresses only when it can. Set a location
  by hand under Locations → Set location."). Expected; one error report per streak,
  repeats coalesced.
- `401 license-key-refused`: the license key's reason, with "Configuration →
  License key".
- `429`: waits for `Retry-After`; the reason says it waits.
- `503`, an answer of the wrong shape: one error report per streak, its id on the
  row and on the map's list.
- `not-public-address`, `address-not-found`: not failures. The reason says it
  ("Only a private address is known for this inference node").

### The read route

```
GET /api/v1/locations/list
permission: inference-nodes:read
```

GET, because it is a read.
Answer:

```json
{
  "requester": {
    "address": "203.0.113.42",
    "location": {"latitude": 47.69, "longitude": 8.63, "city": "Schaffhausen",
                 "country_code": "CH", "source": "ip_geolocation",
                 "located_at": "2026-11-02T16:00:00Z"},
    "no_location_reason": null,
    "error_report_id": null
  },
  "control_plane_nodes": [
    {"control_plane_node_id": "...", "hostname": "cp-1", "location": {...},
     "no_location_reason": null, "error_report_id": null}
  ],
  "inference_nodes": [
    {"inference_node_id": "...", "display_name": "gpu-a",
     "operator_connection_status": "connected",
     "location": null,
     "no_location_reason": "The inference node has reported no public address yet.",
     "error_report_id": null}
  ]
}
```

- `requester` is whoever made the call: the browser for the Locations page, the
  script's machine for an API key client. `address` is the address the control
  plane saw, which is a proxy's address behind a forward proxy.
- `source` is `ip_geolocation` or `manual`. With `ip_geolocation`, the map marks
  the location as approximate.
- `operator_connection_status` is the value `GET /api/v1/inference-nodes/list`
  answers, so both say the same thing.
- The route reads only the database and the instance's memory, except that it may
  send the requester's public address (never a private one), with the stored license
  key, to the license server. A failed requester lookup writes one error report and
  answers its id.

### Line colors

The line to an inference node uses `operator_connection_status`:

- `connected`: white. The normal state draws no attention.
- `updating`: white, dashed.
- `disconnected`, `lost`, `update_failed`: gray, dashed.

The line from the browser to the control plane is white, because the page could
read it. The legend under the map names each color.

### The page

- The map draws the markers from `locations/list` and fits its view to them.
- A list beside the map is always drawn: every marker with its city, its source,
  and, for one without a location, the reason and the error report link. Until
  the answer arrives, the list shows the small spinner.
- A marker's tooltip names the machine, its city, "approximate (from IP
  address)" or "set by hand", and the connection.

## Phase 2: locations set by hand

```
POST /api/v1/inference-nodes/set-location
POST /api/v1/control-plane-nodes/set-location
permission: inference-nodes:write

{"inference_node_id": "...", "location_mode": "manual",
 "latitude": 47.37, "longitude": 8.54}
{"inference_node_id": "...", "location_mode": "automatic"}
```

- `manual` needs both coordinates and stores them; `automatic` clears them.
- IP geolocation keeps running in `manual` mode, so switching back answers at once.
- On the page: "Set location" in the marker's menu, with coordinates typed or a
  click on the map; "Use location from IP address" goes back to `automatic`.
- Every change is audited with the key it was made with.

## Phases

1. The license server endpoint (license server work).
2. Control-plane machine public address, the location columns, the reconciler,
   `locations/list`, the markers, lines, legend and list.
3. Locations set by hand.

## The cold reads

Each excerpt read by a fresh agent shown only the excerpt.

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `POST /v1/network/get-address-locations` with request, answer and errors | Correct: a batch IP lookup that only reads and sends the addresses to the license server. Asked the batch limit, whether one bad address fails the batch, the order, what a 401 means for a retry without the key, how long to keep an answer. | Passes with gaps, each closed above: 100 addresses, `invalid-address` per entry, request order, no retry without the key, 7 days. |
| `POST /api/v1/locations/list` with `browser` | Read correctly as a map read. Doubted the POST, asked whether it sends addresses out or stores anything, and read `browser` as wrong for an API key client. | Fails on two points. GET, `browser` renamed `requester`, and the route's description says what it sends to the license server and that it stores nothing. |

| `GET /api/v1/locations/list` with its shipped description | Correct: reads stored machine locations, may send the requester's address to the license server, keeps it in memory one hour. Asked whether a failed requester lookup writes a report from a GET, whether the license key is sent, whether the cache is per address, and whether a private address is sent. | Passes with gaps, each closed in the route's description: a failed requester lookup writes one report and answers its id, the stored key is sent, the cache is per address, a private address is never sent, and the machines get no lookup from this call. |
| `GET /api/v1/locations/list` after the rename from Maps, with the same description | Correct: lists where the requester, each control-plane machine and each inference node is; stores no location; may send the requester's public address and the license key to the license server. Asked whether that can be switched off and is audited, whether failed lookups coalesce, how a machine location is refreshed, and why `inference-nodes:read` also shows the requester and the control plane. | Passes with gaps. The name reads as intended. The questions are about the feature, not the name, and stay open for phase 3. |

The phase 3 routes are read cold before the change that ships them.

## Decisions for review

- **R1:** The 7-day validity of an answer, confirmed with the license server work.
- **R2, approved 2026-11-02:** The new columns on `inference_nodes` and
  `control_plane_nodes`, and `observed_public_address` on `control_plane_nodes`
  (CLAUDE.md, "extend existing data structures"). Candidates considered and
  rejected: a new `ip_geolocations` table (a second home for a fact the machine's
  row owns); Redis (not authoritative); the audit log and error reports (history,
  not current facts).
- **R3, approved 2026-11-02:** The requester's location is not stored, only kept
  in memory for one hour.
