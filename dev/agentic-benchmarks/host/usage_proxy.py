"""usage_proxy.py LISTEN_HOST:PORT [LISTEN_HOST:PORT ...]: records the usage of every model request.

A pass-through HTTP proxy in front of the OpenAI-compatible API gateway (UPSTREAM, required: the gateway's
https base URL). The client's own Authorization header is forwarded unchanged; the proxy holds no key.
For each request it appends one JSON line to USAGE_LOG (host/start_usage_proxy.sh sets
usage-requests-PORT.jsonl in the work directory):

  time_start, time_end, client_ip, session (the X-Session-Id / X-Harbor-Session header, if any), model,
  stream, http_status, prompt_tokens, completion_tokens, reasoning_tokens, cached_tokens

Token counts are the engine's own usage report from the response (for streams, the final usage chunk;
the proxy adds stream_options.include_usage to streaming requests so the engine sends one, which does not
change generation). A count the response does not carry is written as null ("not reported"), never 0.
Request and response bodies are not stored; only the request's sampling keys (temperature, top_p, top_k,
max_tokens, reasoning_effort, chat_template_kwargs) as request_sampling. When a usage report could not be
read, usage_parse_error says why (the counts stay null).
"""
import http.client
import json
import os
import ssl
import sys
import threading
import time
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

if not os.environ.get("UPSTREAM") or not os.environ.get("USAGE_LOG"):
    raise SystemExit("usage_proxy.py: set UPSTREAM (the API gateway's base URL) and USAGE_LOG (the log file)")
UP = urllib.parse.urlparse(os.environ["UPSTREAM"])
LOG = os.environ["USAGE_LOG"]
LOCK = threading.Lock()
HOP = {"connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailers", "transfer-encoding", "upgrade", "host", "content-length", "accept-encoding"}


def usage_fields(u):
    if not isinstance(u, dict):
        return {"prompt_tokens": None, "completion_tokens": None, "reasoning_tokens": None, "cached_tokens": None}
    cd = u.get("completion_tokens_details") or {}
    pd = u.get("prompt_tokens_details") or {}
    return {"prompt_tokens": u.get("prompt_tokens"), "completion_tokens": u.get("completion_tokens"),
            "reasoning_tokens": cd.get("reasoning_tokens", u.get("reasoning_tokens")),
            "cached_tokens": pd.get("cached_tokens")}


class H(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *a):
        """No access log: every model request is recorded as one JSON line in USAGE_LOG instead."""

    def _proxy(self):
        t0 = time.time()
        n = int(self.headers.get("Content-Length") or 0)
        body = self.rfile.read(n) if n else b""
        model, stream, sampling, parse_error = None, False, None, None
        if body and "json" in (self.headers.get("Content-Type") or ""):
            try:
                j = json.loads(body)
                model, stream = j.get("model"), bool(j.get("stream"))
                # the sampling the client asked for (absent keys are left to the engine's defaults)
                sampling = {k: j[k] for k in ("temperature", "top_p", "top_k", "max_tokens", "max_completion_tokens", "reasoning_effort",
                                              "chat_template_kwargs", "reasoning") if k in j}
                if stream:
                    so = j.get("stream_options") or {}
                    if not so.get("include_usage"):
                        so["include_usage"] = True
                        j["stream_options"] = so
                        body = json.dumps(j).encode()
            except ValueError as e:  # not JSON: forwarded unchanged, the reason is logged
                parse_error = "request body: %s" % e
        hdrs = {k: v for k, v in self.headers.items() if k.lower() not in HOP}
        hdrs["Host"] = UP.netloc
        if body:
            hdrs["Content-Length"] = str(len(body))
        conn = http.client.HTTPSConnection(UP.hostname, UP.port or 443, timeout=3600, context=ssl.create_default_context())
        status, usage = None, None
        try:
            conn.request(self.command, self.path, body=body or None, headers=hdrs)
            r = conn.getresponse()
            status = r.status
            self.send_response(r.status)
            for k, v in r.getheaders():
                if k.lower() not in HOP:
                    self.send_header(k, v)
            chunked = stream or r.getheader("Transfer-Encoding", "").lower() == "chunked"
            if chunked:
                self.send_header("Transfer-Encoding", "chunked")
                self.end_headers()
                buf = b""
                whole = b""
                while True:
                    c = r.read1(65536) if hasattr(r, "read1") else r.read(65536)
                    if not c:
                        break
                    self.wfile.write(b"%x\r\n%s\r\n" % (len(c), c))
                    self.wfile.flush()
                    buf = (buf + c)[-200000:]
                    if not stream:
                        whole += c
                    for line in c.split(b"\n"):
                        if b'"usage"' in line and line.startswith(b"data:"):
                            try:
                                u = json.loads(line[5:].strip()).get("usage")
                                if u:
                                    usage = u
                            except ValueError as e:  # a usage line cut by a chunk boundary
                                parse_error = "stream usage line: %s" % e
                self.wfile.write(b"0\r\n\r\n")
                self.wfile.flush()
                if not stream and usage is None:
                    try:  # a non-streaming answer the gateway sent chunked: one JSON document
                        usage = json.loads(whole).get("usage")
                    except (ValueError, AttributeError) as e:
                        parse_error = "chunked response: %s" % e
            else:
                data = r.read()
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)
                try:
                    usage = json.loads(data).get("usage")
                except (ValueError, AttributeError) as e:
                    parse_error = "response: %s" % e
        except (OSError, http.client.HTTPException) as e:
            parse_error = "upstream: %s: %s" % (type(e).__name__, e)
            if status is None:
                status = 502
                try:
                    self.send_error(502, "usage proxy: upstream error: %s: %s" % (type(e).__name__, e))
                except OSError as e2:  # the client is gone; the upstream error is logged below
                    parse_error += "; answering the client failed: %s" % e2
        finally:
            conn.close()
            rec = {"time_start": t0, "time_end": time.time(), "client_ip": self.client_address[0],
                   "session": self.headers.get("X-Session-Id") or self.headers.get("X-Harbor-Session"),
                   "path": self.path, "model": model, "stream": stream, "http_status": status, "request_sampling": sampling}
            rec.update(usage_fields(usage))
            if parse_error and usage is None:
                rec["usage_parse_error"] = parse_error[:300]
            if self.path.endswith("/chat/completions") or self.path.endswith("/completions"):
                with LOCK, open(LOG, "a") as f:
                    f.write(json.dumps(rec) + "\n")

    do_POST = _proxy
    do_GET = _proxy


def serve(addr):
    host, port = addr.rsplit(":", 1)
    ThreadingHTTPServer.daemon_threads = True
    ThreadingHTTPServer((host, int(port)), H).serve_forever()


if __name__ == "__main__":
    ts = [threading.Thread(target=serve, args=(a,), daemon=True) for a in sys.argv[1:]]
    for t in ts:
        t.start()
    for t in ts:
        t.join()
