"""Which replica serves a request: the llm-d router's endpoint picker, asked per request.

The API gateway runs the llm-d router's endpoint picker (its EPP, llm-d's own code, built
in the gateway's image from its source at a pinned commit) as a child process, and asks it for every request it
can read which replica should serve it. The picker keeps the candidates that recently
served most of the prompt's prefix (so a shared system prompt or an agent loop lands where
its prefix is already in the KV cache) unless they are overloaded, then chooses the one
with the least prompt work in flight, from the engine's own metrics read through the
replica's loopback address (``replica_addresses``); ``picker_configuration`` has the
details.

The protocol is Envoy's external processing service (the Endpoint Picker Protocol,
vendored under ``contracts/vendored/envoy-ext-proc``): one bidirectional stream per
request. The gateway is the proxy side:

1. **Ask.** The request's headers and its whole body (``FULL_DUPLEX_STREAMED`` body mode,
   the only one the picker supports), with the candidate replicas' addresses in the
   ``envoy.lb.subset_hint`` filter metadata, so the picker chooses only among them.
2. **Answer.** The picker names one replica address in the ``envoy.lb`` dynamic metadata
   of its headers response. An address that is not a candidate is a failed answer.
3. **Tell what was served.** The response's headers and its end, with the address that
   served it, so the picker's in-flight counts and prefix index follow what happened.
   Sending this never delays the client: it runs in its own task, and a picker that does
   not take it is abandoned for that request.

**When the picker cannot answer** (not running, no answer within
``DECISION_DEADLINE_SECONDS``, an error status, an answer that is not a candidate, a
broken protocol exchange) the request is routed with a random choice among the same
candidates and is served. That decision is counted (``replica_selection="random_fallback"``
on ``onprem_ai_api_gateway_requests_total``) and each streak of such failures writes one error report
carrying the picker's own words and its recent log; the next decision the picker answers
ends the streak.
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import random
import signal
import time
from collections import deque
from collections.abc import AsyncIterator, Sequence
from enum import Enum
from pathlib import Path

import grpc
from google.protobuf import struct_pb2
from grpc import aio
from pydantic import BaseModel, ConfigDict

from api_gateway.error_reports import FailureStreak, GatewayErrorReportFile
from api_gateway.gateway_metrics import ReplicaSelectionMethod
from api_gateway.replica_addresses import ReplicaAddressBook
from envoy.config.core.v3 import base_pb2
from envoy.service.ext_proc.v3 import external_processor_pb2 as ext_proc_pb
from envoy.service.ext_proc.v3 import external_processor_pb2_grpc as ext_proc_grpc

logger = logging.getLogger("uvicorn.error")

#: How long a request waits for the picker's decision before it is routed at random.
#: A decision is microseconds of work in the picker; the bound is for a picker that
#: stopped answering, and it is what such a picker costs every request until it returns.
DECISION_DEADLINE_SECONDS = 0.25

#: How long the picker may take to tell what was served. Never on the client's path; the
#: bound only keeps an abandoned stream from living on.
SERVED_REPORT_DEADLINE_SECONDS = 10.0

#: The paths whose bodies the picker reads, as the engine receives them. Any other path
#: is routed at random among the candidates, as the rule for it, not as a fallback.
PICKER_READABLE_PATHS = frozenset({"/v1/chat/completions", "/v1/completions"})

#: The metadata keys of the Endpoint Picker Protocol.
SUBSET_HINT_NAMESPACE = "envoy.lb.subset_hint"
SUBSET_HINT_KEY = "x-gateway-destination-endpoint-subset"
DESTINATION_NAMESPACE = "envoy.lb"
DESTINATION_KEY = "x-gateway-destination-endpoint"
DESTINATION_SERVED_KEY = "x-gateway-destination-endpoint-served"

#: The ports the picker listens on inside the gateway's container: the external
#: processing service, its gRPC health service, and its own metrics. The picker binds
#: every address of the container (it has no option for a single address); none is
#: published, so only the control plane's services on its compose network reach them.
PICKER_GRPC_PORT = 9002
PICKER_HEALTH_PORT = 9003
PICKER_METRICS_PORT = 9090

#: How often the picker reads each replica's load from its engine's metrics, through the
#: replica's loopback address and the inference API tunnel: one request per replica per
#: interval.
PICKER_METRICS_REFRESH_INTERVAL = "1s"

#: How old a replica's metrics may be before the picker's utilization detector drops the
#: replica from a decision: three refresh intervals, so one slow read through the
#: inference API tunnel never takes a replica out of routing.
PICKER_METRICS_STALENESS_THRESHOLD = "3s"

#: The prefill rate the prefix affinity filter estimates a replica's wait with, in tokens
#: per second: measured as one request's prefill of a 4,000-token prompt on Qwen3.8 27B
#: NVFP4 on an RTX PRO 6000 Blackwell (12,174 tokens per second). A wrong value only moves
#: the point where a busy warm replica gives way to a cold one; routing measured the same
#: with upstream's default (15,928).
PICKER_PEAK_PREFILL_TOKENS_PER_SECOND = 12000

#: The share of a prompt's prefix blocks a replica must hold to keep the request. The
#: last, partial block of a prompt never matches, and hybrid models (Qwen3.8, Qwen3.6,
#: Nemotron 3) cache in blocks of a thousand tokens or more: a 12,000-token shared prompt
#: then matches 3 of its 4 blocks at most. Upstream's default, 0.8, is set for 64-token
#: blocks and kept almost no request of such a model on its replica; at 0.5 every request
#: of a shared prompt stayed on one replica, under load as well.
PICKER_PREFIX_AFFINITY_THRESHOLD = 0.5

#: Where the gateway's image holds the picker, and the directory the gateway creates if
#: missing and writes two files into at startup: the picker's configuration
#: (config.json) and the endpoints file (endpoints.json, rewritten on every route
#: change). Nothing else in it is read, written or removed. The default is the
#: container's own scratch space, private to the gateway's container.
DEFAULT_PICKER_BINARY = "/opt/llm-d/epp"
DEFAULT_PICKER_WORK_DIRECTORY = "/tmp/llm-d-epp"  # NOSONAR python:S5443 - the container's own /tmp: one user (1000), no other process, not shared with the host

#: How many lines of the picker's own log are kept for an error report.
PICKER_LOG_LINES_KEPT = 200

#: Waits after the picker exited before it is started again: 1, 2, 4 ... seconds, at
#: most 30.
FIRST_RESTART_SECONDS = 1.0
MAXIMUM_RESTART_SECONDS = 30.0

#: How long the picker may take to stop when the gateway stops before it is killed.
PICKER_STOP_GRACE_SECONDS = 5.0

_STRICT = ConfigDict(extra="forbid", frozen=True, strict=True)


class PickerDecision(BaseModel):
    """How one request's replica was chosen, and what to tell the picker afterwards."""

    model_config = _STRICT

    inference_service_replica_id: str
    replica_selection: ReplicaSelectionMethod


def picker_configuration(endpoints_file: Path) -> str:
    """The picker's configuration: llm-d's prefix-cache affinity setup (its "optimized
    baseline"), with replicas from the endpoints file this gateway writes and their load
    from the engines' metrics. JSON, which the picker reads as it reads YAML.

    - **Affinity filter, then load.** ``approx-prefix-cache-producer`` remembers which
      replica served which prompt prefix (its block size follows the engine's own, read
      from ``vllm:cache_config_info``); ``prefix-cache-affinity-filter`` keeps only the
      replicas that hold most of this prompt, unless they are so busy that their estimated
      wait exceeds a cold replica's by more than its limit; ``token-load-scorer`` then
      picks the replica with the fewest uncached tokens in flight
      (``inflight-load-producer``). A weighted prefix score beside load scores, the
      setup before this one, let the load scores pull requests of one prefix apart: under
      load about two thirds of a shared prefix's requests stayed on one replica, here
      nearly all do, with lower time to first token.
    - **The utilization detector is configured, not left to its default.** llm-d adds it
      on its own and drops every replica whose metrics are older than 200 ms before any
      scoring; metrics are read every ``PICKER_METRICS_REFRESH_INTERVAL``, so its default
      dropped replicas at random, the one holding the prompt included. Its staleness limit
      is ``PICKER_METRICS_STALENESS_THRESHOLD``.
    - **peakPrefillThroughput** is what the filter turns tokens in flight into a wait
      with. ``PICKER_PEAK_PREFILL_TOKENS_PER_SECOND`` is measured, not upstream's default
      (calibrated on another model and GPU); routing measured the same with either.
    - **affinityThreshold** is ``PICKER_PREFIX_AFFINITY_THRESHOLD``, below upstream's
      default, because a hybrid model's large cache blocks cap the share a replica can
      match.
    """
    return json.dumps(
        {
            "apiVersion": "llm-d.ai/v1",
            "kind": "EndpointPickerConfig",
            "plugins": [
                {
                    "name": "file-discovery",
                    "type": "file-discovery",
                    "parameters": {"path": str(endpoints_file), "watchFile": True},
                },
                {"type": "approx-prefix-cache-producer"},
                {"type": "inflight-load-producer"},
                {
                    "type": "prefix-cache-affinity-filter",
                    "parameters": {
                        "peakPrefillThroughput": PICKER_PEAK_PREFILL_TOKENS_PER_SECOND,
                        "affinityThreshold": PICKER_PREFIX_AFFINITY_THRESHOLD,
                    },
                },
                {"type": "token-load-scorer"},
                {"type": "max-score-picker"},
                {
                    "name": "utilization-detector",
                    "type": "utilization-detector",
                    "parameters": {
                        "metricsStalenessThreshold": PICKER_METRICS_STALENESS_THRESHOLD
                    },
                },
                {
                    "name": "metrics-source",
                    "type": "metrics-data-source",
                    "parameters": {"interval": PICKER_METRICS_REFRESH_INTERVAL},
                },
                {"name": "metrics-extractor", "type": "core-metrics-extractor"},
            ],
            "schedulingProfiles": [
                {
                    "name": "default",
                    "plugins": [
                        {"pluginRef": "prefix-cache-affinity-filter"},
                        {"pluginRef": "token-load-scorer"},
                        {"pluginRef": "max-score-picker"},
                    ],
                }
            ],
            "flowControl": {"saturationDetector": {"pluginRef": "utilization-detector"}},
            "dataLayer": {
                "injectDefaults": False,
                "discovery": {"endpoints": {"pluginRef": "file-discovery"}},
                "sources": [
                    {
                        "pluginRef": "metrics-source",
                        "extractors": [{"pluginRef": "metrics-extractor"}],
                    }
                ],
            },
        },
        indent=2,
    )


def picker_arguments(configuration_file: Path) -> list[str]:
    """The picker's command line: no Kubernetes, no TLS on loopback, no pprof, no
    tracing exporter, and its log at the level that writes nothing per request."""
    return [
        f"--config-file={configuration_file}",
        "--pool-name=api-gateway",
        "--pool-namespace=onprem-ai",
        f"--grpc-port={PICKER_GRPC_PORT}",
        f"--grpc-health-port={PICKER_HEALTH_PORT}",
        f"--metrics-port={PICKER_METRICS_PORT}",
        "--secure-serving=false",
        "--metrics-endpoint-auth=false",
        "--enable-pprof=false",
        "--tracing=false",
        "--drain-timeout=0s",
        "--v=1",
    ]


class EndpointPickerProcess:
    """The picker as a child process of the gateway: started at startup, started again
    after it exits (1, 2, 4 ... seconds later, at most 30), stopped with the gateway.

    A child process rather than a container beside the gateway: the picker reaches the
    replicas at their loopback addresses and the gateway reaches the picker on loopback,
    which needs one network namespace, and a child process is in it by construction. Its
    output goes to the gateway's own log, prefixed, and its last lines are kept for the
    error report of a decision streak.
    """

    def __init__(self, *, binary: str, work_directory: Path) -> None:
        self._binary = binary
        self.work_directory = work_directory
        self.endpoints_file = work_directory / "endpoints.json"
        self.configuration_file = work_directory / "config.json"
        self._recent_output: deque[str] = deque(maxlen=PICKER_LOG_LINES_KEPT)
        self._process: asyncio.subprocess.Process | None = None
        #: Why the picker is not running, in operator terms, or None while it runs.
        self.not_running_reason: str | None = "the routing component has not started yet"
        self._first_start_attempted = asyncio.Event()

    def recent_output(self) -> str:
        return "\n".join(self._recent_output)

    async def prepare(self) -> None:
        """Write the configuration and an empty endpoints file before the first start."""
        await asyncio.to_thread(self._prepare)

    def _prepare(self) -> None:
        self.work_directory.mkdir(parents=True, exist_ok=True)
        self.configuration_file.write_text(
            picker_configuration(self.endpoints_file), encoding="utf-8"
        )
        if not self.endpoints_file.exists():
            self.endpoints_file.write_text('{"endpoints": []}\n', encoding="utf-8")

    async def first_start_attempted(self) -> None:
        """Return once ``run`` has started the picker for the first time, or has failed
        to: the gateway opens its listeners after this, so that its first child process
        is started while nothing else runs in the gateway."""
        await self._first_start_attempted.wait()

    async def run(self) -> None:
        """Keep the picker running until cancelled; on cancel, stop it."""
        delay = FIRST_RESTART_SECONDS
        try:
            while True:
                started_at = time.monotonic()
                exit_description = await self._run_once()
                self.not_running_reason = exit_description
                logger.error(
                    "The llm-d router's endpoint picker stopped (%s); requests are routed at "
                    "random until it runs again, in %.0f seconds",
                    exit_description,
                    delay,
                )
                if time.monotonic() - started_at > MAXIMUM_RESTART_SECONDS:
                    delay = FIRST_RESTART_SECONDS
                await asyncio.sleep(delay)
                delay = min(delay * 2, MAXIMUM_RESTART_SECONDS)
        finally:
            await self._stop()

    async def _run_once(self) -> str:
        try:
            self._process = await asyncio.create_subprocess_exec(
                self._binary,
                *picker_arguments(self.configuration_file),
                stdin=asyncio.subprocess.DEVNULL,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.STDOUT,
            )
        except OSError as error:
            self._first_start_attempted.set()
            return f"it could not be started from {self._binary} ({type(error).__name__}): {error}"
        self._first_start_attempted.set()
        self.not_running_reason = None
        logger.info(
            "Started the llm-d router's endpoint picker (process %d) with %s",
            self._process.pid,
            self.configuration_file,
        )
        assert self._process.stdout is not None
        async for raw in self._process.stdout:
            line = raw.decode("utf-8", "replace").rstrip()
            self._recent_output.append(line)
            _log_picker_line(line)
        code = await self._process.wait()
        self._process = None
        if code < 0:
            return f"it was ended by signal {signal.Signals(-code).name}"
        return f"it exited with status {code}"

    async def _stop(self) -> None:
        process = self._process
        if process is None or process.returncode is not None:
            return
        process.terminate()
        try:
            await asyncio.wait_for(process.wait(), timeout=PICKER_STOP_GRACE_SECONDS)
        except TimeoutError:
            process.kill()
            await process.wait()


def _log_picker_line(line: str) -> None:
    """One line of the picker's own (JSON) log into the gateway's log, at its severity."""
    try:
        entry = json.loads(line)
    except json.JSONDecodeError:
        logger.info("endpoint picker: %s", line)
        return
    if not isinstance(entry, dict):
        logger.info("endpoint picker: %s", line)
        return
    severity = str(entry.get("severity_text", "INFO")).upper()
    detail = entry.get("error")
    text = str(entry.get("body", line)) + (f": {detail}" if detail else "")
    if severity in {"ERROR", "FATAL", "PANIC"}:
        logger.error("endpoint picker: %s", text)
    elif severity.startswith("WARN"):
        logger.warning("endpoint picker: %s", text)
    else:
        logger.info("endpoint picker: %s", text)


class PickerUnavailable(RuntimeError):
    """The picker did not answer this request with a usable replica; the message is why."""


class _PickerStream:
    """One request's external processing stream: its outbound queue and the call."""

    def __init__(self, stub: ext_proc_grpc.ExternalProcessorStub) -> None:
        self._outbound: asyncio.Queue[ext_proc_pb.ProcessingRequest | None] = asyncio.Queue()
        self.call = stub.Process(self._requests())

    async def _requests(self) -> AsyncIterator[ext_proc_pb.ProcessingRequest]:
        while (message := await self._outbound.get()) is not None:
            yield message

    def send(self, message: ext_proc_pb.ProcessingRequest) -> None:
        self._outbound.put_nowait(message)

    def close_sending(self) -> None:
        self._outbound.put_nowait(None)

    def cancel(self) -> None:
        self.call.cancel()


class EndpointPicker:
    """Asks the picker for each request's replica, with the random fallback.

    ``address`` is the picker's external processing service. ``process``, when given, is
    the child process whose state and log explain a failure.
    """

    def __init__(
        self,
        *,
        book: ReplicaAddressBook,
        address: str = f"127.0.0.1:{PICKER_GRPC_PORT}",
        process: EndpointPickerProcess | None = None,
        decision_deadline_seconds: float = DECISION_DEADLINE_SECONDS,
        choose: random.Random | None = None,
    ) -> None:
        self._book = book
        self._address = address
        self._process = process
        self._decision_deadline_seconds = decision_deadline_seconds
        self._random = choose or random.Random()
        self._channel: aio.Channel | None = None
        self._stub: ext_proc_grpc.ExternalProcessorStub | None = None
        self._streak = FailureStreak(
            domain="replica-selection",
            operation="ask the llm-d router's endpoint picker which replica serves a request",
        )
        # The tasks telling the picker what was served, kept so they are not collected
        # while they run and so shutdown can end them.
        self._served_reports: set[asyncio.Task[None]] = set()

    @property
    def failure_error_report_id(self) -> str | None:
        """The error report of the current streak of failed decisions, or None."""
        return self._streak.error_report_id

    def _stub_of(self) -> ext_proc_grpc.ExternalProcessorStub:
        if self._stub is None:
            self._channel = aio.insecure_channel(self._address)
            self._stub = ext_proc_grpc.ExternalProcessorStub(self._channel)
        return self._stub

    async def aclose(self) -> None:
        for task in list(self._served_reports):
            task.cancel()
        await asyncio.gather(*self._served_reports, return_exceptions=True)
        if self._channel is not None:
            await self._channel.close()
            self._channel = None
            self._stub = None

    def choose_at_random(self, candidates: Sequence[str]) -> str:
        return self._random.choice(list(candidates))

    async def pick(
        self,
        *,
        candidates: Sequence[str],
        method: str,
        path: str,
        headers: Sequence[tuple[str, bytes]],
        body: bytes,
        routing_model_id: str,
    ) -> tuple[PickerDecision, ServedReport | None]:
        """The replica (by id) one request goes to, among ``candidates`` (replica ids).

        Never raises for a picker failure: a request the picker cannot read is routed at
        random by rule, and one it should have answered and did not is routed at random
        as a fallback, which is counted and reported. The second value, when not None, is
        what the caller hands what was served (``ServedReport.served``).
        """
        if path.split("?", 1)[0] not in PICKER_READABLE_PATHS or method.upper() != "POST":
            return (
                PickerDecision(
                    inference_service_replica_id=self.choose_at_random(candidates),
                    replica_selection=ReplicaSelectionMethod.RANDOM,
                ),
                None,
            )
        endpoints: dict[str, str] = {}
        for replica_id in candidates:
            entry = self._book.of_replica(replica_id)
            if entry is not None:
                endpoints[entry.endpoint] = replica_id
        try:
            if not endpoints:
                raise PickerUnavailable(
                    "no candidate replica has a loopback address the endpoint picker can "
                    "reach yet"
                )
            stream = _PickerStream(self._stub_of())
            try:
                endpoint = await asyncio.wait_for(
                    self._ask(stream, endpoints, method, path, headers, body),
                    timeout=self._decision_deadline_seconds,
                )
            except TimeoutError as error:
                stream.cancel()
                raise PickerUnavailable(
                    f"it gave no decision within {self._decision_deadline_seconds * 1000:.0f} ms"
                ) from error
            except BaseException:
                stream.cancel()
                raise
        except PickerUnavailable as failure:
            return self._fallback(candidates, routing_model_id, failure), None
        self._streak.succeeded()
        report = ServedReport(stream, endpoint)
        return (
            PickerDecision(
                inference_service_replica_id=endpoints[endpoint],
                replica_selection=ReplicaSelectionMethod.LLM_D_ROUTER,
            ),
            report,
        )

    async def _ask(
        self,
        stream: _PickerStream,
        endpoints: dict[str, str],
        method: str,
        path: str,
        headers: Sequence[tuple[str, bytes]],
        body: bytes,
    ) -> str:
        hint = struct_pb2.Struct()
        hint.update({SUBSET_HINT_KEY: sorted(endpoints)})
        metadata = base_pb2.Metadata()
        metadata.filter_metadata[SUBSET_HINT_NAMESPACE].CopyFrom(hint)
        header_map = base_pb2.HeaderMap(
            headers=[
                base_pb2.HeaderValue(key=":method", raw_value=method.upper().encode("ascii")),
                base_pb2.HeaderValue(key=":path", raw_value=path.encode("latin-1")),
                base_pb2.HeaderValue(key=":scheme", raw_value=b"http"),
            ]
            + [
                base_pb2.HeaderValue(key=name.lower(), raw_value=value)
                for name, value in headers
                if not name.startswith(":") and name.lower() not in _NOT_FOR_THE_PICKER
            ]
        )
        stream.send(
            ext_proc_pb.ProcessingRequest(
                request_headers=ext_proc_pb.HttpHeaders(headers=header_map),
                metadata_context=metadata,
            )
        )
        stream.send(
            ext_proc_pb.ProcessingRequest(
                request_body=ext_proc_pb.HttpBody(body=body, end_of_stream=True),
                metadata_context=metadata,
            )
        )
        endpoint: str | None = None
        echoed_to_end = False
        try:
            while not echoed_to_end:
                answer = await stream.call.read()
                if answer is aio.EOF:
                    raise PickerUnavailable(
                        f"it ended the exchange before its decision ({await _status_text(stream)})"
                    )
                kind = answer.WhichOneof("response")
                if kind == "immediate_response":
                    immediate = answer.immediate_response
                    raise PickerUnavailable(
                        f"it refused the request with HTTP {immediate.status.code}: "
                        f"{immediate.body.decode('utf-8', 'replace')[:500] or '<no detail>'}"
                    )
                if kind == "request_headers":
                    endpoint = _destination(answer)
                elif kind == "request_body":
                    # The picker echoes the body back, the way a proxy would forward it;
                    # its last chunk ends the request half of the exchange.
                    mutation = answer.request_body.response.body_mutation
                    echoed_to_end = (
                        mutation.WhichOneof("mutation") != "streamed_response"
                        or mutation.streamed_response.end_of_stream
                    )
                else:
                    raise PickerUnavailable(
                        f"it answered a request with a {kind or 'empty'} message, which the "
                        "Endpoint Picker Protocol does not send there"
                    )
        except grpc.RpcError as error:
            raise PickerUnavailable(_rpc_error_text(error)) from error
        if endpoint is None:
            raise PickerUnavailable("its answer named no destination endpoint")
        if endpoint not in endpoints:
            raise PickerUnavailable(
                f"it chose {endpoint}, which is not one of the candidates "
                f"({', '.join(sorted(endpoints))})"
            )
        if self._book.at_endpoint(endpoint) is None:
            raise PickerUnavailable(
                f"it chose {endpoint}, a replica that left the route table while it decided"
            )
        return endpoint

    def _fallback(
        self, candidates: Sequence[str], routing_model_id: str, failure: PickerUnavailable
    ) -> PickerDecision:
        why = str(failure)
        if self._process is not None and self._process.not_running_reason is not None:
            why = f"{why}; the endpoint picker is not running: {self._process.not_running_reason}"
        message = (
            f"The API gateway could not ask its routing component (the llm-d router's endpoint "
            f"picker) which replica of model {routing_model_id!r} serves a request, so it "
            f"chose one at random: {why}. Requests keep being served; repeated prompts are "
            "slower while this lasts."
        )
        files = (
            [
                GatewayErrorReportFile(
                    name="endpoint-picker.log",
                    description="The last lines the llm-d router's endpoint picker wrote.",
                    text=self._process.recent_output() or "<the endpoint picker wrote nothing>",
                )
            ]
            if self._process is not None
            else None
        )
        self._streak.failed(message, failure, files=files)
        return PickerDecision(
            inference_service_replica_id=self.choose_at_random(candidates),
            replica_selection=ReplicaSelectionMethod.RANDOM_FALLBACK,
        )

    def served(self, report: ServedReport | None, status_code: int,
               headers: Sequence[tuple[str, bytes]]) -> None:
        """Tell the picker, in the background, that the request it routed was served
        with this status and headers. Never waits and never raises."""
        if report is None:
            return
        task = asyncio.create_task(report.send(status_code, headers))
        self._served_reports.add(task)
        task.add_done_callback(self._served_reports.discard)

    def abandoned(self, report: ServedReport | None) -> None:
        """The request the picker routed was never sent: end its stream."""
        if report is not None:
            report.stream.cancel()


#: Headers the picker is not shown: framing it does not need, and the client's
#: credentials, which nothing past this gateway receives from it.
_NOT_FOR_THE_PICKER = frozenset(
    {"authorization", "x-api-key", "cookie", "content-length", "connection",
     "transfer-encoding", "host"}
)


class ServedReport:
    """What the picker is told after the response: which endpoint served the request,
    the response's status and headers, and the end of the response."""

    def __init__(self, stream: _PickerStream, endpoint: str) -> None:
        self.stream = stream
        self.endpoint = endpoint

    async def send(self, status_code: int, headers: Sequence[tuple[str, bytes]]) -> None:
        served = struct_pb2.Struct()
        served.update({DESTINATION_SERVED_KEY: self.endpoint})
        metadata = base_pb2.Metadata()
        metadata.filter_metadata[DESTINATION_NAMESPACE].CopyFrom(served)
        header_map = base_pb2.HeaderMap(
            headers=[base_pb2.HeaderValue(key=":status", raw_value=str(status_code).encode())]
            + [
                base_pb2.HeaderValue(key=name.lower(), raw_value=value)
                for name, value in headers
                if not name.startswith(":")
            ]
        )
        try:
            self.stream.send(
                ext_proc_pb.ProcessingRequest(
                    response_headers=ext_proc_pb.HttpHeaders(headers=header_map),
                    metadata_context=metadata,
                )
            )
            self.stream.send(
                ext_proc_pb.ProcessingRequest(
                    response_body=ext_proc_pb.HttpBody(body=b"", end_of_stream=True)
                )
            )
            self.stream.close_sending()
            async with asyncio.timeout(SERVED_REPORT_DEADLINE_SECONDS):
                while (await self.stream.call.read()) is not aio.EOF:
                    pass
        except (grpc.RpcError, TimeoutError) as error:
            # Bookkeeping for the picker's next decisions, not part of any answer: a
            # picker that does not take it is the same picker the next decision finds
            # unavailable, and that decision reports it.
            logger.debug("The endpoint picker did not take what was served: %s", error)
        finally:
            self.stream.cancel()


def _destination(answer: ext_proc_pb.ProcessingResponse) -> str | None:
    namespace = answer.dynamic_metadata.fields.get(DESTINATION_NAMESPACE)
    if namespace is None or namespace.WhichOneof("kind") != "struct_value":
        return None
    value = namespace.struct_value.fields.get(DESTINATION_KEY)
    if value is None or value.WhichOneof("kind") != "string_value":
        return None
    # The picker may name several endpoints, the first one first, for a proxy that
    # retries; this gateway sends to the first.
    return value.string_value.split(",", 1)[0].strip() or None


async def _status_text(stream: _PickerStream) -> str:
    try:
        code = await stream.call.code()
        details = await stream.call.details()
    except grpc.RpcError as error:
        return _rpc_error_text(error)
    return f"gRPC {code.name}: {details or '<no detail>'}"


def _rpc_error_text(error: grpc.RpcError) -> str:
    code = error.code() if hasattr(error, "code") else None
    details = error.details() if hasattr(error, "details") else str(error)
    if code == grpc.StatusCode.UNAVAILABLE:
        return f"it is not reachable on its loopback port ({details})"
    name = code.name if isinstance(code, Enum) else str(code)
    return f"gRPC {name}: {details or '<no detail>'}"


def picker_binary() -> str:
    return os.getenv("API_GATEWAY_ENDPOINT_PICKER_BINARY", DEFAULT_PICKER_BINARY)


def picker_work_directory() -> Path:
    return Path(os.getenv("API_GATEWAY_ENDPOINT_PICKER_DIRECTORY", DEFAULT_PICKER_WORK_DIRECTORY))


__all__ = [
    "DECISION_DEADLINE_SECONDS",
    "PICKER_READABLE_PATHS",
    "EndpointPicker",
    "EndpointPickerProcess",
    "PickerDecision",
    "ServedReport",
    "picker_arguments",
    "picker_binary",
    "picker_configuration",
    "picker_work_directory",
]
