// Package redaction is the one redactor this inference node has.
//
// Spec section 10: it replaces bearer tokens; Hugging Face access tokens
// (`hf_` and the token's characters) wherever they stand; values under keys or environment
// names matching `password`, `secret`, `token`, `api_key`/`apikey`,
// `license_key`, `authorization`; signed URL query parameters
// (`X-Amz-Signature`, `X-Amz-Credential`, `sig`, `token`); URL userinfo of any
// scheme; and PEM blocks. It is applied to error messages, error context,
// stack traces, log lines, events, `Env` in container inspect output and the
// replica spec.
//
// Non-secret detail is retained in full. An operator has to be able to act on
// what is left (CLAUDE.md error transparency), so nothing here shortens a
// message except the explicit caps, and nothing replaces a reason with a class
// name.
//
// It is the one redactor for operator-visible text on this node, and its
// coverage is complete: every secret shape the operator-visible surfaces can
// carry is replaced here, and nothing else on the node re-implements
// redaction.
package redaction
