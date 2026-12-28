# Log sources still needed for memory investigations

See [GPU observability](../architecture/gpu-observability.md) for measurements
and [the management stream](../../contracts/management.md) for live output,
archiving and host log reads.

## Output from a previous process

A current replica read cannot explain a crash when a replacement has
already started. Decide how to identify the previous process, how much to
retain and how to return the output through `logs/read`. A live follow can
drop or shorten lines, so it cannot provide a complete failure record.

## More host journals

Consider a fixed list of root programs, Docker, `nvidia-persistenced`,
`nvidia-fabricmanager` and time synchronization services. Decide which
units the inference node's service account may read. Redact on the node
before sending the result. Report missing journal privileges explicitly.

## Service and access logs

No backend instance holds all the machines' service logs. Evaluate a shared
store such as VictoriaLogs and decide retention and redaction before adding
these sources. Keep the two read permissions separate.

- `control-plane-logs:read` covers service diagnostics for administrators,
  operators and viewers.
- `access-logs:read` covers requests and sign-ins, including user names,
  client addresses and key names. Only administrators and viewers hold it.
