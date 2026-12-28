# Reads for agents and the web UI

The MCP catalog is built from the API routes. The route declarations in
`control_plane/agent_reads.py` make each read's audience explicit. The
following rules also apply to new routes.

- **R1. Shared implementation.** MCP, HTTP and Socket.IO call the same
  functions for validation, facts and business rules. The response shape
  depends on the reader.
- **R2. Identical writes.** A change through MCP and the API has the same
  operation, permission check and audit record.
- **R3. Shared reads where possible.** Give agents a separate read when a
  page's response does not answer their question directly.
- **R4. Socket.IO serves the frontend.** An agent uses a request and response
  for information a page gets from a live snapshot.
- **R5. Explicit inclusion.** Declare a read as shared, replaced by a named
  agent read, agents only, or excluded with a reason. The route inventory
  checks for missing declarations.
- **R6. Bounded defaults.** Keep the default answer within 10,000 characters.
  Test it with large records. Return more detail on request.
- **R7. Agents-only routes.** A dedicated read goes through the usual sign-in,
  permissions, input validation, error reporting and audit paths. It is
  omitted from OpenAPI and has no compatibility promise for HTTP scripts.
