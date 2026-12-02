# WebSocket Tunnel Pitfalls: What to Expect Before We Build One

> **Kind:** research ahead of the work, not an incident. Every other learning
> here records something that broke on our hardware. This one collects what has
> broken for others who carry a long-lived, multiplexed, mutually authenticated
> tunnel over WebSocket, which the inference node transport is
> (`docs/architecture/inference-node-transport.md`).
>
> **Why now:** our stack is WebSocket over outer TLS, inner TLS 1.3 with the
> node certificate, HTTP/2 framing inside, gRPC on top, and connections that stay
> open for days. Each layer has failure modes. Most of them show up only through
> a customer's proxy, at the edge proxy's reload, or after a control plane
> restart with 2,000 inference nodes reconnecting at once.
>
> **How to read it:** each pitfall says what happens, gives the evidence (linked),
> and states what our design does about it. Unmeasured claims are marked
> "to verify".

**Date:** 2026-10-10
**Scope:** layers 1 to 3 of the inference node transport, the edge proxy
(nginx), the inference node transport endpoint, and the networks between an
inference node and the control plane.

## 1. Middleboxes between the inference node and the control plane

### 1.1 A TLS inspection proxy decrypts the outer TLS, and some read the WebSocket too

Zscaler, Fortinet and Palo Alto now decrypt WebSocket traffic and scan it
message by message for data loss prevention, antivirus and intrusion
prevention. They were built for Copilot-style chat traffic
([Zscaler ZIA WebSocket inspection](https://www.zscaler.com/blogs/product-insights/securing-ai-communication-protocols-websocket-zia),
[FortiOS WebSocket inspection](https://docs.fortinet.com/document/fortigate/8.0.0/new-features/245440/enhanced-utm-protection-with-websocket-traffic-inspection)).
Zscaler Private Access can block on message size and on fragments per message
([Zscaler WebSocket controls](https://help.zscaler.com/zpa/configuring-websocket-controls)).

**Expect:** a proxy that reads every message sees only ciphertext of the inner
TLS, and it may classify that ciphertext:
- as unknown binary, and block or log it;
- as a message over its size limit (F5 ASM defaults to 10,000 bytes for binary
  messages, [F5 WebSocket security](https://techdocs.f5.com/en-us/bigip-14-0-0/big-ip-asm-implementations-14-0-0/securing-applications-that-use-websocket.html));
- as too many fragments.

**Our design:** inner TLS keeps prompts unreadable (R3), but it cannot stop a
proxy that blocks what it cannot read.
- Keep each WebSocket message below 16 KiB, roughly one TLS record, so size
  limits rarely fire.
- Never fragment a message.
- Name the refusal clearly. A connection the proxy closes right after the
  upgrade, or after the first large message, is reported as "a network device
  between this inference node and the control plane closed the connection;
  exempt the control plane's address from inspection".

### 1.2 The upgrade itself is dropped by default on some proxies

Squid, the most common open-source forward proxy, removes the `Upgrade` header
unless an administrator allows it with `http_upgrade_request_protocols`. The
backend then sees a plain GET and answers 400
([Squid http_upgrade_request_protocols](https://www.squid-cache.org/Doc/config/http_upgrade_request_protocols/)).
The protocol name is matched case-sensitively and must be `websocket`
([squid-users](https://lists.squid-cache.org/pipermail/squid-users/2020-October/022832.html)).
Any HTTP/1.0 hop drops the upgrade too: hop-by-hop headers are not forwarded
([nginx WebSocket proxying](https://nginx.org/en/docs/http/websocket.html)).
A Stack Overflow thread reports explicit proxies blocking the upgrade before it
reaches the server
([Stack Overflow](https://stackoverflow.com/questions/9551043/debugging-websocket-failures-behind-corporate-proxy-firewall)).

**Expect:** "HTTP 400" or "200 instead of 101" at the inference node, never
reaching our edge.

**Our design:**
- Through an explicit forward proxy, the node uses HTTP CONNECT. The outer TLS
  and the upgrade then run end to end inside the CONNECT tunnel, so a plain
  forwarding proxy never sees the upgrade.
- An upgrade answered with anything but 101 is reported with the status, the
  `Server` and `Via` headers, and a bounded body. That is how an operator learns
  which device refused.

### 1.3 Idle timeouts everywhere, and TCP keepalive does not help

Every hop has an idle timeout. Common defaults:

| Hop | Default idle timeout |
|---|---|
| nginx | 60 s |
| AWS ALB | 60 s |
| Cloudflare | 100 s |
| HAProxy | 50 to 60 s |
| Google Cloud LB | 30 s |

([websocket.org heartbeat guide](https://websocket.org/guides/heartbeat/),
[AWS ALB attributes](https://docs.aws.amazon.com/elasticloadbalancing/latest/application/edit-load-balancer-attributes.html),
[IBM](https://cloud.ibm.com/docs/containers?topic=containers-cs_ingress_websocket)).
Python's `websockets` library pings every 20 s because HTTP/1.1 infrastructure
closes idle connections after 30 to 120 s
([websockets keepalive](https://websockets.readthedocs.io/en/stable/topics/keepalive.html)).
TCP keepalive does not count, because proxies measure application data.
AWS ALB also ignores HTTP/2 PING frames for its idle timeout. Px, an NTLM proxy
helper, defaults to a 30 s idle timeout for CONNECT sessions
([px README](https://github.com/genotrance/px/blob/bc491cb318a2aeb2626f5ec66fdde5f2763f0160/README.md)).

**Expect:** connections that die at exactly 30, 60 or 100 s of quiet. That
happens on the metrics connection between writes, and on a file transfer
connection between attempts.

**Our design:**
- Liveness stays message-driven: today's 3 s heartbeats on the management stream
  and the inference API tunnel are well under every timeout.
- Every connection of the new transport sends WebSocket ping frames from the
  node every 20 s, the `websockets` default. That covers the connections without
  an application heartbeat (metrics, file transfers, enrollment).
- WebSocket pings are traffic at the WebSocket layer, so a proxy that reads
  frames counts them. HTTP/2 PING frames inside the inner TLS do not reach any
  middlebox.

### 1.4 Antivirus and inspection proxies buffer, so messages arrive late or never

FortiGate in proxy mode holds a payload until it has inspected all of it
([FortiOS proxy mode](https://docs.fortinet.com/document/fortigate/8.0.0/administration-guide/969330/proxy-mode-inspection)).
A desktop antivirus web shield delivered WebSocket pongs but silently swallowed
data messages
([socketio/engine.io#123](https://github.com/socketio/engine.io/issues/123)).

**Expect:** the connection is open and pings pass, but data stalls. The
heartbeat sees no answer to its messages while the WebSocket ping works.

**Our design:**
- Liveness is judged by our own messages inside the inner TLS (the management
  stream and tunnel heartbeats), never by WebSocket pongs.
- A connection whose WebSocket pongs arrive while heartbeats do not is reported
  as its own failure: "a network device is holding back data". It is not
  reported as a lost connection.

### 1.5 Detecting a load balancer by probing does not work reliably

Teleport tunnels its protocols through a WebSocket upgrade when a layer 7 load
balancer is in the way, and decides that by probing with a custom ALPN
([Teleport TLS routing behind ALB](https://goteleport.com/blog/tls-routing-behind-alb/),
[RFD 0123](https://fossies.org/linux/teleport/rfd/0123-tls-routing-behind-layer7-lb.md)).
The probe guessed wrong when a reverse proxy answered with EOF instead of an
ALPN alert, and agents failed until an environment variable forced the upgrade
([gravitational/teleport#66657](https://github.com/gravitational/teleport/issues/66657)).

**Our design:** confirms the decision of 2026-10-10. One transport, always
WebSocket, with no probing and no switching (R8). Teleport's own escape hatch
was "always upgrade".

### 1.6 A proxy can cut the upgrade header occasionally, not always

cloudflared users saw `Upgrade: websocket` lost on the way to the origin, at
first only over QUIC. Later the same happened over HTTP/2 for hours, then fixed
itself ([cloudflare/cloudflared#1652](https://github.com/cloudflare/cloudflared/issues/1652)).

**Expect:** a node that connected for weeks gets 400 on reconnect, then recovers
without anyone changing anything.

**Our design:** a refused upgrade is retried with the normal backoff and writes
one error report per streak (CLAUDE.md, error classification). It is never
treated as permanent.

### 1.7 Forward proxies that need authentication

Corporate proxies often require NTLM or Kerberos (Negotiate). The Go WebSocket
libraries do not do proxy authentication themselves. Gorilla needed years to get
HTTPS proxy support, and Kubernetes had to fall back from WebSocket to SPDY when
`kubectl exec` broke behind HTTPS proxies
([kubernetes #126134](https://github.com/kubernetes/kubernetes/issues/126134),
[fix #126231](https://github.com/kubernetes/kubernetes/pull/126231),
[HTTPS proxy support #129872](https://github.com/kubernetes/kubernetes/pull/129872)).
Libraries exist for NTLM and Negotiate in Go
([proxykit](https://pkg.go.dev/github.com/durck/proxykit)).

**Our design:**
- The node dials the proxy itself (`outboundproxy`) and hands the WebSocket
  library a finished connection. Nothing depends on the library's proxy code.
- Proxy authentication is out of scope today: Basic credentials in the proxy URL
  work, NTLM and Kerberos do not.
- That is a known gap to list in the operator documentation, not a silent
  failure. A 407 answer is reported with the schemes the proxy offered.

## 2. The edge proxy (nginx)

### 2.1 Upgrade forwarding needs explicit configuration

nginx drops `Upgrade` and `Connection` unless they are set again, and needs
`proxy_http_version 1.1` before 1.29.7
([nginx WebSocket proxying](https://nginx.org/en/docs/http/websocket.html)).
Hard-coding `Connection: upgrade` breaks keepalive on plain requests in the same
location. Use the `map $http_upgrade $connection_upgrade`
([RTWebSocket](https://www.real-time-websocket.com/real-time-protocol-selection-architecture/browser-compatibility-polyfills/configuring-nginx-for-websocket-upgrades/)).
Our `nginx.conf` already has that map for Socket.IO.

**Our design (package C):** reuse the existing map; the `control-plane-edge`
gate tests the 101 path and the refusal of a plain GET.

### 2.2 `proxy_read_timeout` kills quiet connections at 60 s

The default 60 s applies between two reads, also to an upgraded WebSocket
([nginx proxy module](https://nginx.org/en/docs/http/ngx_http_proxy_module.html)).

**Our design:** the node's 20 s WebSocket ping and the 3 s heartbeats keep the
edge busy. The timeout stays at today's 60 s for node connections, so a dead node
is still noticed.

### 2.3 Reloads leave old workers alive as long as WebSockets are open

On reload, old workers keep their open WebSocket connections until those close.
Busy deployments accumulated "worker process is shutting down" processes and the
memory grew
([kubernetes/ingress-nginx#1088](https://github.com/kubernetes/ingress-nginx/pull/1088)).
`worker_shutdown_timeout` ends them, but ends every connection it catches,
including requests in flight
([Stack Overflow](https://stackoverflow.com/questions/63821421/nginx-reload-ignores-worker-shutdown-timeout),
[nginx mailing list](https://mailman.nginx.org/pipermail/nginx/2024-March/OIVAURCFJ7NLMZNYKEIIYQZN2USXNTCJ.html)).

**Expect:** our edge reloads on every certificate change and revocation
(`edge-entrypoint.sh` watches `certificates.ready`). With 2,000 inference nodes
and node connections that last days, each reload leaves one generation of old
workers behind. Several reloads in a day stack up.

**Our design (to decide in package C):**
- Measure memory per idle connection in nginx first (to verify).
- Then pick one of two options:
  1. A `worker_shutdown_timeout` of a few minutes, accepting that each node
     reconnects once after a reload, with jitter.
  2. Route node connections around reloads by giving the transport endpoint its
     own listener behind a TCP (stream) proxy.

  Option 1 is simpler, and the reconnect is cheap for us. Reconnects already
  have backoff with jitter.
- Either way the gate measures workers after repeated reloads.

### 2.4 nginx cannot proxy WebSocket over HTTP/2 (RFC 8441)

nginx only proxies the HTTP/1.1 upgrade. RFC 8441 (WebSocket over HTTP/2
extended CONNECT) is not supported in either direction, and nginx has said it
will not add it without demand
([nginx trac #1992](https://trac.nginx.org/nginx/ticket/1992),
[nginx/nginx#1034](https://github.com/nginx/nginx/issues/1034)).

**Expect:** a node must negotiate HTTP/1.1 on the outer TLS. If its client
offers `h2` in ALPN and the edge accepts it, there is no upgrade.

**Our design:** the node's outer TLS offers only `http/1.1` in ALPN on these
paths. This also keeps the door to an HTTP/2 binding (RFC 8441) open only as a
future binding (R7), not something we rely on.

## 3. The WebSocket library (coder/websocket)

### 3.1 The default read limit is 32 KiB per message

`coder/websocket` closes the connection with `StatusMessageTooBig` above 32,768
bytes unless `SetReadLimit` raises it ([read.go](https://ref.gotd.dev/src/github.com/coder/websocket/read.go.html)).
Its `NetConn` adapter disables the limit, with `SetReadLimit(-1)`
([netconn.go](https://github.com/coder/websocket/blob/master/netconn.go)). The
limit used to surprise users of the adapter
([coder/websocket#382](https://github.com/coder/websocket/issues/382)).

**Our design:** we use `NetConn`, so the inner TLS sees a byte stream. Then:
- Set an explicit read limit (64 KiB, above our 16 KiB writes) rather than
  none. An unlimited read is a memory denial-of-service from anyone who passed
  the upgrade, before the inner TLS has authenticated anything.
- Test both the limit and the reason.

### 3.2 A deadline closes the whole connection

In `coder/websocket`'s `NetConn`, a read or write deadline that fires during an
active read or write closes the WebSocket. Most `net.Conn` implementations only
interrupt the call ([netconn.go](https://github.com/nhooyr/websocket-old/blob/master/netconn.go)).

**Expect:** any code inside (`crypto/tls`, the HTTP/2 framer) that uses deadlines
for short waits kills the connection instead of retrying.

**Our design:** deadlines are set only to end the connection. The transport
package's tests prove that a timed-out read ends the connection with a reason
naming the deadline.

### 3.3 Every `Write` is one message; the context bounds the lifetime

Each `Write` on the `NetConn` becomes one WebSocket message, and the context
passed in ends every read and write when cancelled.

**Our design:**
- Writes from the inner TLS are TLS records (up to about 16 KiB), which keeps
  messages small (see 1.1).
- The context is the connection's own, cancelled on close. It is never a
  request context, or one request's end would close the connection.

### 3.4 Compression: memory per connection, and CRIME-style leaks

permessage-deflate costs per connection memory (roughly 70 KiB to 320 KiB of
zlib state depending on settings)
([websockets compression](https://websockets.readthedocs.io/en/10.0/topics/compression.html),
[RTWebSocket](https://www.real-time-websocket.com/real-time-protocol-selection-architecture/message-framing-and-serialization/permessage-deflate-compression-trade-offs/)).
RFC 7692 warns about CRIME when compression and secrets share a context
([RFC 7692](https://datatracker.ietf.org/doc/html/rfc7692)).

**Our design:** compression off. The payload is inner-TLS ciphertext, which does
not compress, so we would pay the memory and gain nothing.

## 4. The layers inside

### 4.1 TCP over TCP: no meltdown, but head-of-line blocking

Tunnelling TCP packets inside TCP makes two congestion control loops fight
("TCP meltdown")
([OpenVPN](https://openvpn.net/as-docs/faq-tcp-meltdown.html),
[cloudnetworking.pro](https://cloudnetworking.pro/tcp-over-tcp-is-a-bad-idea/)).
That applies to VPNs that carry IP packets. A stream proxied next to TCP (a byte
stream copied to a local socket) is not the same and avoids most of it
([Hacker News discussion](https://news.ycombinator.com/item?id=41934992)).

**Expect for us:**
- No meltdown. We carry streams, not packets: a byte stream is copied to the
  engine's loopback socket, which has its own short TCP.
- Head-of-line blocking stays: one lost packet on the node's connection stalls
  every stream on it for one retransmission. That is the same as today with gRPC,
  and is why the connections stay separate by kind.

### 4.2 TLS inside TLS is recognizable on the wire

Researchers fingerprinted encapsulated TLS handshakes inside encrypted tunnels
(including WebSocket over TLS) with over 70% detection and very few false
positives, from packet sizes and timing alone
([USENIX Security 2024](https://www.usenix.org/conference/usenixsecurity24/presentation/xue-fingerprinting)).

**Expect:** a network operator, or a security product, can tell the inference
node runs a tunnel. Our goal is confidentiality, not hiding that a tunnel exists,
so this is acceptable. A security product that blocks "unknown tunnels" falls
under 1.1, and an exemption fixes it.

### 4.3 Go `crypto/tls`: key updates are answered, not initiated

Go answers a peer's TLS 1.3 KeyUpdate but has no public API to send one itself
([conn.go](https://github.com/golang/go/blob/master/src/crypto/tls/conn.go)).
Recent fixes in this code: a deadlock with several KeyUpdate messages in one
record ([CVE-2026-32283, golang/go#78334](https://github.com/golang/go/issues/78334))
and unlimited KeyUpdate messages forcing work
([CVE-2026-56862, golang/go#80528](https://github.com/golang/go/issues/80528)).

**Expect:** the proposal's "regular rekeying" (from WireGuard) cannot be done by
sending TLS 1.3 KeyUpdate from Go today.

**Our design:**
- The proposal changes: rekeying by renewing the connection. The node closes
  and reopens each connection after a maximum age (proposed 24 hours, with
  jitter), the way TLS sessions are usually limited. Each new handshake has new
  ephemeral keys (forward secrecy).
- The release must use a Go version with both fixes. The repository pins Go
  1.27.2 (to verify the fixes are in it).
- Treat `crypto/tls` CVEs as urgent from now on: it guards the inner security
  layer.

### 4.4 HTTP/2 over a custom connection: roles and settings are on us

`golang.org/x/net/http2` serves on any `net.Conn` through `ServeConn`
([x/net/http2](https://pkg.go.dev/golang.org/x/net/http2)), and its client can
take an existing connection, so the reversed roles (node as HTTP/2 server)
are possible without a fork. The server advertises
`SETTINGS_ENABLE_CONNECT_PROTOCOL` for extended CONNECT unless that is turned off
([server.go](https://github.com/golang/net/blob/master/http2/server.go)).

**Expect:** the defaults (stream windows, maximum concurrent streams, frame
sizes) are tuned for web servers. A node serving many long token streams and a
few large uploads needs them set on purpose.

**Our design:**
- Every HTTP/2 setting is written in code with its reason, as
  `grpc_transport.py` does for the gRPC server today.
- Extended CONNECT is accepted only on the inference API tunnel connection.

## 5. Load and failure at scale

### 5.1 Thundering herd after a control plane restart

When a server restarts, every client sees the close at once. Without jitter,
their retries arrive in waves and can keep the server down
([websocket.org reconnection](https://websocket.org/guides/reconnection/),
[RTWebSocket backoff](https://www.real-time-websocket.com/backend-websocket-connection-management/auto-reconnection-strategies/exponential-backoff-with-jitter-for-websocket-reconnects/),
[Evil Martians](https://evilmartians.com/chronicles/connection-avalanche-safety-tips-and-prepping-for-realtime-applications)).
Full jitter (`random(0, min(cap, base * 2^n))`) gives the lowest peak.

**Expect:** 2,000 nodes times five connections, each with outer TLS, a WebSocket
upgrade and inner TLS, after every control plane update.

**Our design:**
- The node's reconnect loops already jitter, but only by 0.8 to 1.2 of the
  backoff (`managementstream/client.go`). That is not full jitter.
- Decided (human, 2026-10-10): the first reconnect after an established
  connection ends is immediate, with no wait, so a small deployment recovers at
  once. Only a failed attempt waits, with full jitter: random 0 to 1 s, then
  0 to 2, 0 to 4 ... up to 30 s.
- The transport endpoint limits new connections per second (admission control).
  It refuses the excess cheaply, at the WebSocket upgrade and before the inner
  TLS handshake, with HTTP 503 and a random `Retry-After` of 1 to 5 s. At scale
  the first wave is spread by this refusal, not by a fixed wait on every node.
- Slow drain (closing connections over a window on restart, Evil Martians):
  deferred, can be added later.

### 5.2 Slow consumers grow memory without a leak

A peer that stops reading (a suspended machine, a black-holed NAT entry) makes
the sender's queue grow forever. A close handshake waits for an answer that
never comes
([RTWebSocket slow consumers](https://www.real-time-websocket.com/backend-websocket-connection-management/backpressure-and-flow-control/fixing-slow-consumer-memory-growth/),
[websockets memory](https://websockets.readthedocs.io/en/stable/topics/memory.html),
[nodejs/undici#5539](https://github.com/nodejs/undici/pull/5539)).

**Our design:**
- HTTP/2 flow control inside bounds what each stream may queue (R6).
- The endpoint bounds bytes queued per connection.
- A connection that has neither drained nor answered a ping across two intervals
  is closed hard. That is a TCP close, without waiting for a WebSocket close
  handshake.

### 5.3 Connection counts and file descriptors

Every proxied WebSocket holds a file descriptor on both sides of nginx
([websocket.org nginx guide](https://websocket.org/guides/infrastructure/nginx/)).
Already noted in the plan: `worker_connections 16384` and
`worker_rlimit_nofile`. The same applies to the transport endpoint's own
process limits.

## 6. Prior art that walked the same road

- **Kubernetes** moved `kubectl exec` and `port-forward` from SPDY to WebSocket
  because proxies and gateways no longer passed SPDY
  ([Kubernetes blog](https://kubernetes.io/blog/2024/08/20/websockets-transition/),
  [KEP-4006](https://www.kubernetes.dev/resources/keps/4006/)). Lessons:
  - It kept a fallback, and needed it twice (HTTPS proxies, see 1.7).
  - `port-forward` tunnels SPDY inside WebSocket rather than redesigning
    framing, the same choice we made with HTTP/2 inside.
  - It added an extra authorization check on the upgrade request itself.
- **Teleport** carries its whole protocol, including mutual TLS with its own
  certificate authority, inside a WebSocket behind TLS-terminating load
  balancers. Inside, it verifies its own CA rather than the system roots,
  as our proposal does (RFD 0123).
- **cloudflared** reversed HTTP/2 roles over its outbound connection (the
  origin side serves streams the edge opens). It falls back from QUIC to HTTP/2
  when UDP is blocked, and remembers the protocol that worked
  ([cloudflared protocol.go](https://github.com/cloudflare/cloudflared/blob/master/connection/protocol.go),
  [CHANGES](https://github.com/cloudflare/cloudflared/blob/733bfb93/CHANGES.md)).

## Changes this research makes to the plan

These are proposals for the human; none is applied to the plan yet.

1. **WebSocket ping every 20 s** on every node connection, from the node
   (1.3).
2. **Messages of at most 16 KiB, never fragmented; read limit 64 KiB; no
   compression** (1.1, 3.1, 3.4).
3. **Outer TLS offers only `http/1.1`** on node connections (2.4).
4. **Rekeying by connection renewal** after a maximum age with jitter, instead of
   TLS KeyUpdate (4.3). The proposal's WireGuard section is rewritten in the
   same change.
5. **Immediate first reconnect, full jitter only after a failure, and a cheap
   refusal with `Retry-After` at the transport endpoint** (5.1, decided). Slow
   drain is deferred.
6. **Bounded queues and a hard close for stalled connections** (5.2).
7. **An edge reload strategy** for long-lived connections, decided in package C
   with measured numbers (2.3).
8. **Named refusals** for every middlebox symptom: a refused upgrade with status
   and `Via`, a proxy that holds data back, a 407 with its schemes, a close
   right after the upgrade (1.1, 1.2, 1.4, 1.7). Each one carries its next step
   for the operator.
9. **Operator documentation**: what a customer's network must allow (WebSocket
   upgrade to the control plane address, no inspection of it, idle timeout over
   60 s), and the known gap of NTLM and Kerberos proxy authentication.
10. **A test matrix in package A** with a test proxy for each case: Squid-style
    upgrade stripping, an HTTP/1.0 hop, an inspecting proxy with a message size
    limit, a buffering proxy, a 30 s idle timeout, and a proxy asking for
    authentication.
