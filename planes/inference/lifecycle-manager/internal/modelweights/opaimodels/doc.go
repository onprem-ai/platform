// Package opaimodels is the OnPrem AI model storage provider client that
// feeds the download manager's four seams.
//
//   - The constructor's policy check: verifying signatures requires a signer
//     identity; the issuer is optional.
//   - Name validation of a repository and of a file path inside it.
//   - The model storage operations the node consumes (list, access, read a
//     small file), resolved by the control plane over the management
//     stream. The node holds no license key: the optional license key lives
//     only in the control plane, which asks the license server for listings
//     and short-lived signed URLs on the node's behalf, so this client's
//     authentication is the node's connection (internal/modelstorage).
//   - The immutable inventory walk is modelweights.SnapshotModel; this
//     package feeds it the transport closures.
//   - Sigstore verification over sigstore-go in sigstore.go, against the
//     OnPrem AI trusted root the release carries (trust/).
//
// Errors cross this boundary classified: transientError for temporary
// failures the download engine retries with backoff, providerError for
// permanent operator-facing refusals. Both carry the complete reason,
// redacted per internal/redaction, and never a signed URL or license key.
package opaimodels
