"""The DevOps agent: a chat on the DevOps Agent page whose model operates the control
plane through the same commands the pages and MCP use.

- ``tools``: what the model may call -- the MCP catalog's area tools and
  ``describe_operation``, run in process as the signed-in account, plus the metrics
  tools (query, chart, metric names) and ``wait_seconds``.
- ``prompt``: the system prompt, with the current time on every model call.
- The agent skills (``control_plane.agent_skills``, ``agent-skills/<name>/SKILL.md``):
  the prompt lists their frontmatter, ``read_skill`` reads one; an MCP client reads the
  same skills (docs/architecture/devops-agent.md).
- ``threads``: the conversations, as records in PostgreSQL (``devops_agent_threads``,
  ``devops_agent_messages``, ``devops_agent_tool_calls``).
- ``runner``: one run of the LangGraph tool-calling loop over one conversation, its
  events streamed to the page, every step stored as it completes.
- ``api``: the thread routes (``/api/v1/devops-agent/threads/...``).
- ``socket_events``: the page's chat over the one Socket.IO connection.
"""
