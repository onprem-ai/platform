"""A DevOps agent conversation as a Markdown file (``threads/download``).

Each message under a heading with its role and time; the agent's tool calls with their
arguments, and each call's result, in fenced blocks inside a collapsible ``<details>``
(GitHub, GitLab and most Markdown viewers fold it), so a long result does not bury the
conversation. A fence is longer than any run of backticks in its content, so a result
that holds Markdown itself cannot end its block early.
"""

import json
import re
from datetime import datetime

from control_plane.devops_agent.threads import (
    COMPACTION_SUMMARY_ROLE,
    DevopsAgentMessageView,
    DevopsAgentThreadSummary,
)

_BACKTICK_RUN = re.compile(r"`+")


def _fenced(text: str, language: str = "") -> str:
    longest = max((len(run) for run in _BACKTICK_RUN.findall(text)), default=0)
    fence = "`" * max(3, longest + 1)
    return f"{fence}{language}\n{text.rstrip()}\n{fence}"


def _moment(moment: datetime) -> str:
    return moment.strftime("%Y-%m-%d %H:%M:%S UTC")


def _arguments_text(arguments: dict | str) -> tuple[str, str]:
    if isinstance(arguments, dict):
        return json.dumps(arguments, indent=2, ensure_ascii=False), "json"
    return arguments, ""


def thread_markdown(
    thread: DevopsAgentThreadSummary, messages: list[DevopsAgentMessageView]
) -> str:
    """The conversation as one Markdown document."""
    call_ids = {call.tool_call_id for message in messages for call in message.tool_calls}
    results_by_call_id = {
        message.tool_call_id: message
        for message in messages
        if message.role == "tool" and message.tool_call_id in call_ids
    }
    lines = [
        f"# {thread.title or 'DevOps agent conversation'}",
        "",
        f"- Conversation: `{thread.devops_agent_thread_id}`",
        f"- Started: {_moment(thread.created_at)}",
        f"- Last activity: {_moment(thread.last_activity_at)}",
        f"- Messages: {thread.message_count}",
        "",
    ]
    for message in messages:
        if message.role == "tool":
            if message.tool_call_id in results_by_call_id:
                continue
            # A result whose call is not in the conversation: shown on its own.
            lines += [f"## Tool result: {message.tool_name} ({_moment(message.created_at)})", ""]
            lines += [_fenced(message.content), ""]
            continue
        if message.role == "user":
            lines += [f"## Operator ({_moment(message.created_at)})", "", message.content.strip(), ""]
            continue
        if message.role == COMPACTION_SUMMARY_ROLE:
            lines += [
                f"## Conversation compacted ({_moment(message.created_at)})",
                "",
                "From here on the agent read this summary instead of the answers and tool "
                f"results before message {message.first_kept_position}:",
                "",
                message.content.strip(),
                "",
            ]
            continue
        if message.content.strip() or not message.tool_calls:
            lines += [f"## Agent ({_moment(message.created_at)})", ""]
            if message.content.strip():
                lines += [message.content.strip(), ""]
        if message.stopped_by_operator:
            lines += ["*Stopped by the operator.*", ""]
        for call in message.tool_calls:
            arguments, language = _arguments_text(call.arguments)
            result = results_by_call_id.get(call.tool_call_id)
            lines += [
                "<details>",
                f"<summary>Tool call: {call.tool_name} ({_moment(message.created_at)})</summary>",
                "",
                "Arguments:",
                "",
                _fenced(arguments, language),
                "",
            ]
            if result is None:
                lines += ["No result: the call did not answer.", ""]
            else:
                lines += [f"Result ({_moment(result.created_at)}):", "", _fenced(result.content), ""]
            lines += ["</details>", ""]
    return "\n".join(lines).rstrip() + "\n"
