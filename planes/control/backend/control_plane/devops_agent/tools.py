"""What the DevOps agent's model may call.

Two kinds of tool, both run as the signed-in account:

- **The control plane's commands**: the MCP endpoint's hierarchical tools, generated
  from the routes (``<area>_read``, ``<area>_change``, ``describe_operation``), called
  in process through ``ControlPlaneMcpServer.call_tool_with_credential`` with the
  account's browser session. Every route checks the account's permissions, writes its
  audit record and answers its own error text, exactly as for the page and for an
  agent on ``/mcp``; the agent can do nothing its account cannot.
- **The agent's own tools**: ``query_metrics``, ``render_chart`` and
  ``list_time_series_names`` over the ``/api/v1/time-series`` reads (through the same in-process
  route calls, so the account needs ``metrics:read``), ``read_skill`` for the agent skills
  the system prompt lists (``control_plane.agent_skills``), and ``wait_seconds`` between checks of a long
  operation.

Every tool answers text. A failed call answers text that starts with ``Error``: the one
failure signal the page reads to draw a tool card as failed, live and when a thread is
reopened (``tool_result_failed``).
"""

import asyncio
import json
import time
from collections.abc import Awaitable, Callable
from typing import Any

import httpx
import mcp_types as types
from langchain_core.tools import BaseTool, StructuredTool

from control_plane.agent_skills import list_skills, read_skill
from control_plane.mcp_endpoint import ControlPlaneMcpServer
from control_plane.outbound_http import AsyncHttpClient
from control_plane.request_identity import mcp_tool_call

#: The prefix a tool result carries when the call failed.
TOOL_FAILURE_PREFIX = "Error"

#: The most characters of one tool result the model reads. A larger answer is cut with
#: the reason, so one oversized answer cannot fill the model's context; a narrower
#: query (an id, a filter) answers in full.
TOOL_RESULT_CHARACTER_LIMIT = 64_000

#: How long one ``wait_seconds`` call may wait. Longer waits are several calls with a
#: state check between them.
MAXIMUM_WAIT_SECONDS = 300

#: The metrics store's retention, which no query window can reach past.
METRICS_RETENTION_DAYS = 30

#: VictoriaMetrics refuses a range query with more points per series than this.
MAXIMUM_POINTS_PER_SERIES = 30_000

#: The number of points a suggested step aims for: enough for a chart, few enough for
#: the model's context.
TARGET_POINTS_PER_RANGE = 200

_STEP_UNIT_SECONDS = {"s": 1, "m": 60, "h": 3600, "d": 86400, "w": 604800}

#: Steps to suggest, ascending: (seconds, step).
_STEP_LADDER = (
    (15, "15s"), (30, "30s"), (60, "1m"), (300, "5m"), (900, "15m"), (1800, "30m"),
    (3600, "1h"), (10800, "3h"), (21600, "6h"), (43200, "12h"), (86400, "1d"),
)

RANGE_CHART_TYPES = ("line", "bar")
INSTANT_CHART_TYPES = ("donut", "radar", "sankey")
RADAR_MINIMUM_SERIES = 3

RENDER_CHART_TOOL = "render_chart"

READ_SKILL_TOOL = "read_skill"


def tool_result_failed(result: str) -> bool:
    """Whether a tool result reports a failure: it starts with ``Error`` and a space or
    a colon. A result that merely mentions an error ("GPU Xid errors over time") is a
    success."""
    return result.startswith((f"{TOOL_FAILURE_PREFIX} ", f"{TOOL_FAILURE_PREFIX}:"))


def cut_for_model_context(text: str) -> str:
    if len(text) <= TOOL_RESULT_CHARACTER_LIMIT:
        return text
    return (
        text[:TOOL_RESULT_CHARACTER_LIMIT]
        + f"\n... cut: the answer is {len(text)} characters, more than the "
        f"{TOOL_RESULT_CHARACTER_LIMIT} one tool result carries. Narrow the query (an id, "
        "a filter) for the complete answer."
    )


def _step_seconds(step: str) -> float | None:
    """Seconds of a simple step ('30s', '5m', bare seconds); None for anything else."""
    text = step.strip()
    try:
        return float(text)
    except ValueError:
        pass
    unit = text[-1:].lower()
    if unit not in _STEP_UNIT_SECONDS:
        return None
    try:
        return float(text[:-1]) * _STEP_UNIT_SECONDS[unit]
    except ValueError:
        return None


def suggested_step(window_seconds: float) -> str:
    """The smallest listed step that gives at most ``TARGET_POINTS_PER_RANGE`` points."""
    minimum = window_seconds / TARGET_POINTS_PER_RANGE
    for seconds, step in _STEP_LADDER:
        if seconds >= minimum:
            return step
    return f"{int(minimum // 86400) + 1}d"


def resolve_moment(value: str | float | int, now_seconds: float) -> float | None:
    """Unix seconds for a moment the model wrote: unix seconds, 'now', or a relative
    duration such as '-30m' or '-1d'. None for anything else."""
    if isinstance(value, (int, float)):
        return now_seconds + value if value < 0 else float(value)
    text = value.strip().lower()
    try:
        number = float(text)
    except ValueError:
        number = None
    if number is not None:
        return now_seconds + number if number < 0 else number
    if text == "now":
        return now_seconds
    if text.startswith("-"):
        seconds = _step_seconds(text[1:])
        if seconds is not None:
            return now_seconds - seconds
    return None


def window_problem(start_seconds: float, end_seconds: float, step: str, now_seconds: float) -> str | None:
    """Why a range window cannot answer, in words the model acts on; None when it can."""
    retention_floor = now_seconds - METRICS_RETENTION_DAYS * 86400
    if end_seconds < start_seconds:
        return f"{TOOL_FAILURE_PREFIX}: end is before start. Use start=\"-30m\", end=\"now\"."
    if end_seconds < retention_floor:
        return (
            f"{TOOL_FAILURE_PREFIX}: the window ends before the metrics store's "
            f"{METRICS_RETENTION_DAYS}-day retention, so no data can exist there. The current "
            f"unix time is {int(now_seconds)} (the Current time section of your instructions). "
            'Use relative moments: start="-30m", end="now".'
        )
    if start_seconds > now_seconds + 3600:
        return (
            f"{TOOL_FAILURE_PREFIX}: the window lies in the future. The current unix time is "
            f"{int(now_seconds)}."
        )
    step_seconds = _step_seconds(step)
    if step_seconds:
        points = (end_seconds - start_seconds) / step_seconds
        if points > MAXIMUM_POINTS_PER_SERIES:
            return (
                f"{TOOL_FAILURE_PREFIX}: this window and step give {int(points)} points per "
                f"series; the metrics store refuses more than {MAXIMUM_POINTS_PER_SERIES}. Use "
                f'step="{suggested_step(end_seconds - start_seconds)}", or a shorter window.'
            )
    return None


def _failure_of(response: httpx.Response) -> str:
    """A refused metrics read as the model reads it: the status and the route's reason."""
    try:
        payload = response.json()
    except ValueError:
        payload = response.text
    detail = payload.get("detail", payload) if isinstance(payload, dict) else payload
    return f"{TOOL_FAILURE_PREFIX} {response.status_code}: {detail}"


#: A route call with the account's credential: (method, path, query) -> response.
RouteCall = Callable[[str, str, dict[str, Any]], Awaitable[httpx.Response]]


class DevopsAgentTools:
    """The tools of one run, acting as one signed-in account.

    ``credential_headers`` is the account's credential for the in-process route calls:
    the browser session's ``Cookie`` header the account's Socket.IO connection carries.
    """

    def __init__(
        self,
        *,
        mcp_server: ControlPlaneMcpServer,
        client: AsyncHttpClient,
        credential_headers: dict[str, str],
        source_address: str | None,
        origin: str | None,
    ) -> None:
        self._mcp_server = mcp_server
        self._client = client
        self._credential_headers = credential_headers
        self._source_address = source_address
        self._origin = origin

    async def _get(self, path: str, query: dict[str, Any]) -> httpx.Response:
        with mcp_tool_call(
            self._source_address, origin=self._origin, through_mcp_endpoint=False
        ):
            return await self._client.get(
                path,
                params={key: value for key, value in query.items() if value is not None},
                headers=self._credential_headers,
            )

    async def _control_plane_tool(self, name: str, arguments: dict[str, Any]) -> str:
        with mcp_tool_call(
            self._source_address, origin=self._origin, through_mcp_endpoint=False
        ):
            result: types.CallToolResult = await self._mcp_server.call_tool_with_credential(
                name, arguments, self._credential_headers
            )
        text = "\n".join(
            block.text for block in result.content if isinstance(block, types.TextContent)
        )
        if result.is_error:
            return f"{TOOL_FAILURE_PREFIX}: {text}"
        return cut_for_model_context(text)

    def _control_plane_langchain_tool(self, tool: types.Tool) -> BaseTool:
        name = tool.name

        async def call(**arguments: Any) -> str:
            return await self._control_plane_tool(name, arguments)

        return StructuredTool.from_function(
            coroutine=call,
            name=name,
            description=tool.description or tool.title or name,
            args_schema=tool.input_schema,
        )

    async def query_metrics(
        self,
        query: str,
        start: str | float | None = None,
        end: str | float | None = None,
        step: str | None = None,
    ) -> str:
        given = {name for name, value in (("start", start), ("end", end), ("step", step)) if value is not None}
        if given and len(given) < 3:
            missing = ", ".join(sorted({"start", "end", "step"} - given))
            return f"{TOOL_FAILURE_PREFIX}: a range query needs start, end and step; missing: {missing}"
        if not given:
            response = await self._get("/api/v1/time-series/query", {"query": query})
        else:
            assert start is not None and end is not None and step is not None
            now_seconds = time.time()
            start_seconds = resolve_moment(start, now_seconds)
            end_seconds = resolve_moment(end, now_seconds)
            if start_seconds is None or end_seconds is None:
                return (
                    f"{TOOL_FAILURE_PREFIX}: start or end is not a moment. Use a relative "
                    'duration like "-30m", the word "now", or unix seconds.'
                )
            problem = window_problem(start_seconds, end_seconds, step, now_seconds)
            if problem is not None:
                return problem
            response = await self._get(
                "/api/v1/time-series/query-range",
                {"query": query, "start": start_seconds, "end": end_seconds, "step": step},
            )
        if not response.is_success:
            return _failure_of(response)
        return cut_for_model_context(json.dumps(response.json(), indent=1))

    async def render_chart(
        self,
        chart_type: str,
        query: str,
        title: str,
        unit: str | None = None,
        start: str | float | None = None,
        end: str | float | None = None,
        step: str | None = None,
        source_label: str | None = None,
        target_label: str | None = None,
    ) -> str:
        del unit, title  # The page reads both from the call's arguments.
        if chart_type not in RANGE_CHART_TYPES + INSTANT_CHART_TYPES:
            return (
                f"{TOOL_FAILURE_PREFIX}: chart_type must be one of "
                f"{', '.join(RANGE_CHART_TYPES + INSTANT_CHART_TYPES)}"
            )
        if chart_type == "sankey" and (source_label is None or target_label is None):
            return (
                f"{TOOL_FAILURE_PREFIX}: a sankey chart needs source_label and target_label, "
                "the two labels of the query's 'sum by (...)'"
            )
        if chart_type != "sankey" and (source_label is not None or target_label is not None):
            return f"{TOOL_FAILURE_PREFIX}: source_label and target_label are for sankey charts only"
        window: tuple[float, float] | None = None
        if chart_type in RANGE_CHART_TYPES:
            if start is None or end is None or step is None:
                return f"{TOOL_FAILURE_PREFIX}: line and bar charts need start, end and step"
            now_seconds = time.time()
            start_seconds = resolve_moment(start, now_seconds)
            end_seconds = resolve_moment(end, now_seconds)
            if start_seconds is None or end_seconds is None:
                return (
                    f"{TOOL_FAILURE_PREFIX}: start or end is not a moment. Use a relative "
                    'duration like "-24h", the word "now", or unix seconds.'
                )
            problem = window_problem(start_seconds, end_seconds, step, now_seconds)
            if problem is not None:
                return problem
            window = (start_seconds, end_seconds)
            response = await self._get(
                "/api/v1/time-series/query-range",
                {"query": query, "start": start_seconds, "end": end_seconds, "step": step},
            )
        else:
            if start is not None or end is not None or step is not None:
                return (
                    f"{TOOL_FAILURE_PREFIX}: donut, radar and sankey charts read one instant "
                    "query; leave out start, end and step"
                )
            response = await self._get("/api/v1/time-series/query", {"query": query})
        if not response.is_success:
            return _failure_of(response)
        series = response.json().get("series", [])
        if not series:
            return f"{TOOL_FAILURE_PREFIX}: the query answered no series. Change the query or the window."
        if chart_type == "radar" and len(series) < RADAR_MINIMUM_SERIES:
            return (
                f"{TOOL_FAILURE_PREFIX}: a radar chart needs at least {RADAR_MINIMUM_SERIES} "
                f"series and the query answered {len(series)}. Use a donut or bar chart."
            )
        if chart_type == "sankey":
            assert source_label is not None and target_label is not None
            missing = sorted(
                label
                for label in {source_label, target_label}
                if any(label not in each["labels"] for each in series)
            )
            if missing:
                return (
                    f"{TOOL_FAILURE_PREFIX}: the series carry no label {', '.join(missing)}; "
                    f"aggregate with sum by ({source_label}, {target_label}) (...)"
                )
        most_points = max(len(each["points"]) for each in series)
        answer = (
            f"The chart is shown to the operator: {len(series)} series, up to {most_points} "
            "points each. Do not repeat its data as text."
        )
        if window is not None:
            # The fixed window the chart was drawn for, which the page reads so a
            # reopened thread draws the same window and not one relative to a later now.
            answer += f" [window: start={int(window[0])} end={int(window[1])}]"
        return answer

    async def list_time_series_names(self, name_filter: str | None = None) -> str:
        response = await self._get("/api/v1/time-series/list-names", {"name_filter": name_filter})
        if not response.is_success:
            return _failure_of(response)
        payload = response.json()
        names = payload.get("metric_names", [])
        if not names:
            return "No metric name matches. Try a shorter name_filter, or none."
        header = f"{payload.get('total_matching', len(names))} metric names match"
        if payload.get("total_matching", 0) > len(names):
            header += f" (the first {len(names)} are listed)"
        return cut_for_model_context("\n".join([header, *names]))

    @staticmethod
    async def read_skill(name: str) -> str:
        skill = await asyncio.to_thread(read_skill, name)
        if skill is None:
            known = ", ".join(summary.name for summary in await asyncio.to_thread(list_skills))
            return f"{TOOL_FAILURE_PREFIX}: there is no skill {name!r}. The skills are: {known}."
        return f"# Skill: {skill.name}\n\n{skill.body}"

    @staticmethod
    async def wait_seconds(seconds: float, reason: str) -> str:
        if not 1 <= seconds <= MAXIMUM_WAIT_SECONDS:
            return f"{TOOL_FAILURE_PREFIX}: seconds must be from 1 to {MAXIMUM_WAIT_SECONDS}, not {seconds}"
        await asyncio.sleep(seconds)
        return f"Waited {seconds:g} seconds ({reason}). Check the state you waited for again now."

    def langchain_tools(self) -> list[BaseTool]:
        """Every tool of the run, as the model is offered them."""
        own_tools: list[BaseTool] = [
            StructuredTool.from_function(
                coroutine=self.query_metrics,
                name="query_metrics",
                description=(
                    "Query the metrics store with PromQL/MetricsQL for data YOU reason over; "
                    "to SHOW the operator data, use render_chart instead. Instant query: only "
                    "`query`. Range query: also start, end and step, e.g. start=\"-30m\", "
                    "end=\"now\", step=\"30s\". Answers labeled series as JSON."
                ),
                args_schema=_QUERY_METRICS_SCHEMA,
            ),
            StructuredTool.from_function(
                coroutine=self.render_chart,
                name=RENDER_CHART_TOOL,
                description=(
                    "Show the operator a chart of a PromQL/MetricsQL query in the chat. Use it "
                    "for every request to see, plot, graph or trend data; never paste the data "
                    "as text afterwards. 'line' (trends) and 'bar' (per-window amounts) need "
                    "start, end and step; 'donut' (shares), 'radar' (compare 3 or more series) "
                    "and 'sankey' (flow between two labels, needs source_label and "
                    "target_label) read one instant query."
                ),
                args_schema=_RENDER_CHART_SCHEMA,
            ),
            StructuredTool.from_function(
                coroutine=self.list_time_series_names,
                name="list_time_series_names",
                description=(
                    "List the metric names the metrics store holds, optionally those "
                    "containing a text such as 'gpu'. Look a name up here before you query "
                    "it; never invent a metric name."
                ),
                args_schema=_LIST_METRIC_NAMES_SCHEMA,
            ),
            StructuredTool.from_function(
                coroutine=self.read_skill,
                name=READ_SKILL_TOOL,
                description=(
                    "Read one skill: the steps for one kind of task, with pointers "
                    "(docs:<group>/<topic>/<file>) to the documents that hold the detail. Read the "
                    "skill whose description matches the task before you start it."
                ),
                args_schema=_READ_SKILL_SCHEMA,
            ),
            StructuredTool.from_function(
                coroutine=self.wait_seconds,
                name="wait_seconds",
                description=(
                    "Wait 1 to 300 seconds between two checks of a long operation (a deploy, a "
                    "download). Check the state again after each wait. Never wait for the "
                    "operator's next message: when your work is done, end your answer."
                ),
                args_schema=_WAIT_SECONDS_SCHEMA,
            ),
        ]
        control_plane_tools = [
            self._control_plane_langchain_tool(tool) for tool in self._mcp_server.tools()
        ]
        return control_plane_tools + own_tools


_MOMENT = {
    "type": ["string", "number"],
    "description": (
        'A relative duration like "-30m", "-24h", "-7d", the word "now", or unix seconds.'
    ),
}
_STEP = {
    "type": "string",
    "description": (
        "The distance between points. Aim for 50 to 300 points: 30m window -> '30s', "
        "24h -> '5m', 7d -> '1h', 30d -> '6h'."
    ),
}

_QUERY_METRICS_SCHEMA: dict[str, Any] = {
    "type": "object",
    "properties": {
        "query": {"type": "string", "description": "A PromQL/MetricsQL expression."},
        "start": _MOMENT,
        "end": _MOMENT,
        "step": _STEP,
    },
    "required": ["query"],
}

_RENDER_CHART_SCHEMA: dict[str, Any] = {
    "type": "object",
    "properties": {
        "chart_type": {"type": "string", "enum": list(RANGE_CHART_TYPES + INSTANT_CHART_TYPES)},
        "query": {"type": "string", "description": "A PromQL/MetricsQL expression."},
        "title": {"type": "string", "description": "The title shown above the chart."},
        "unit": {"type": "string", "description": "The unit of the values, like 'C', '%', 'GB'."},
        "start": _MOMENT,
        "end": _MOMENT,
        "step": _STEP,
        "source_label": {"type": "string", "description": "Sankey only: the flow's source label."},
        "target_label": {"type": "string", "description": "Sankey only: the flow's target label."},
    },
    "required": ["chart_type", "query", "title"],
}

_LIST_METRIC_NAMES_SCHEMA: dict[str, Any] = {
    "type": "object",
    "properties": {
        "name_filter": {
            "type": "string",
            "description": "A case-insensitive part of the name, like 'gpu' or 'token'.",
        }
    },
}

_READ_SKILL_SCHEMA: dict[str, Any] = {
    "type": "object",
    "properties": {
        "name": {
            "type": "string",
            "description": "The skill's name, as the system prompt lists it.",
        },
    },
    "required": ["name"],
}

_WAIT_SECONDS_SCHEMA: dict[str, Any] = {
    "type": "object",
    "properties": {
        "seconds": {"type": "number", "minimum": 1, "maximum": MAXIMUM_WAIT_SECONDS},
        "reason": {
            "type": "string",
            "description": "What you wait for, like 'the replica is starting'. The operator sees it.",
        },
    },
    "required": ["seconds", "reason"],
}
