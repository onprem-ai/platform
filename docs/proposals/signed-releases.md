# Signed releases

Status: proposed. The checks only warn; making them mandatory is a separate decision,
[#48](https://github.com/onprem-ai/platform/issues/48). Model weights from onprem.ai's own model storage are signed and checked
today ([model-weight-providers.md](../architecture/model-weight-providers.md)). Releases
are not: "Trust is TLS to the release server plus the SHA-256 of every file against the
manifest. Manifests are not signed."
([release-and-distribution.md](../architecture/release-and-distribution.md)).

This proposal is the platform's side: what the release server publishes, what each
program of the platform checks, and in which order the checks become mandatory. How the
release server makes the signatures is not part of it.

## Why

The release record (`manifest.json`) names every file of a release by SHA-256 and every
control-plane image by digest. Every program checks every file against it. That finds a
broken download. It does not find a changed release: anyone who can replace files on the
release server can replace the record and its digest too, and the install scripts at
`get.onprem.ai` are not protected at all.

A signature over the record closes this. One signature covers the whole release, because
the record names everything else by digest.

## What the release server publishes

| File | Signs |
|---|---|
| `platform/releases/v<release>/manifest.json.sigstore.json` | the exact bytes of that release's `manifest.json` |
| `platform/install.sh.sigstore.json`, `node/install.sh.sigstore.json`, `control-plane/install.sh.sigstore.json` | the exact bytes of the install script beside it |

Each file is a Sigstore bundle, the same format as `SHA256SUMS.sigstore.json` of model
weights:

- The signing certificate chains to the onprem.ai root certificate in the trusted root
  the platform already carries for model weights
  (`planes/inference/lifecycle-manager/internal/modelweights/opaimodels/trust/onprem-ai-trusted-root.json`).
- Its subject alternative name is `https://onprem.ai/signing/release-updates` (model
  weights: `https://onprem.ai/signing/model-weights`), with the extended key usage code
  signing.
- Every signature is an entry in the public Rekor log and carries a trusted timestamp.
  The bundle holds both, so a check needs no network.

Rules the platform can rely on:

- Every published release gets a signed record, older releases and candidates included.
- The release server keeps offering every release, signed or not. Offering only signed
  releases is part of making signatures mandatory ([#48](https://github.com/onprem-ai/platform/issues/48)).
- No existing file changes. `manifest.json`, `manifest.json.sha256` and the answer of the
  update API keep their form.
- Not signed: the frozen files (`latest.json`, `update-paths.json`, `update-steps.json`;
  [updates.md](../architecture/updates.md), "The frozen files"), because only code that
  cannot check a signature reads them; and the answer of the update API, because it only
  names a release, and that release's record is checked.

## What the platform checks

Every program that reads a release record checks the record's signature first, then the
record's digest, then each file, as today. The policy is the one for model weights, with
the release identity:

- the certificate chains to the onprem.ai root in the trusted root;
- its subject alternative name is exactly `https://onprem.ai/signing/release-updates`;
- it has the extended key usage code signing;
- the timestamp is within the certificate's validity;
- the log entry is valid.

| Program | When | Check |
|---|---|---|
| `install.sh` (`platform`, `node`, `control-plane`) | a first install or a reinstall | downloads the verifier for its target, checks the verifier against a SHA-256 written into the script, then checks the record's signature with it |
| `onprem-ai-ctl` | `install`, and `update` on the machine | checks the signature of every record it reads |
| the control plane | when it builds an update offer (`software_updates/routes.py`, `_checked_manifest`) | checks the signature with the verifier in the backend image; the offer's `manifest_sha256` then pins the sidecar, the update job and the inference nodes, as today |
| `onprem-ai-node` | `install` or an update, also when the control plane gave the digest | checks the signature of every record it reads |

The update sidecar and the update job need no new check: they take the record by the
digest the control plane checked.

**Downgrade.** The control plane refuses an offered target lower than its installed
release. This never applies to the release the control plane pins for an inference node,
or to a rollback to a release already on the machine: a wrong refusal there would strand
an installation. To check during implementation: which programs refuse a lower target
today.

**A failed check** uses these codes, in the error report and in the command's message:
as a warning now, and as a refusal once signatures are mandatory ([#48](https://github.com/onprem-ai/platform/issues/48)).

| Code | Meaning |
|---|---|
| `release-signature-missing` | the release has no `manifest.json.sigstore.json` |
| `release-signature-invalid` | the bundle does not verify against the record's bytes, its log entry or its timestamp |
| `release-signer-not-allowed` | the certificate does not chain to the onprem.ai root or has another identity |

Every message of a failed check follows the message layout (`DEVELOPMENT.md`, "Error messages:
layout, length and cropping") and says three things the cold reads asked about: nothing
on the machine changed; the check needs no network and does not use the machine's clock
(it uses the signed timestamp); there is no setting to skip it.

- `release-signature-missing` from a mirror is expected: the fix names the files to copy
  beside the record. From the release server it is unexpected and writes an error report.
- `release-signature-invalid` and `release-signer-not-allowed` are unexpected: the release
  may have been changed. They write an error report, and the fix is to contact support
  with its id, not to retry from another source.

## The verifier

```text
$ onprem-ai-verify --help
Usage: onprem-ai-verify FILE --bundle BUNDLE --identity URI

Checks that FILE is exactly the file that the holder of the signing identity URI
signed. BUNDLE is the Sigstore bundle published beside FILE (for example
manifest.json.sigstore.json beside manifest.json). The trusted root is built in: the
onprem.ai root certificate, and the keys of the public Sigstore log and timestamp
authority. URI must match the certificate's identity exactly. The check reads FILE and
BUNDLE, writes nothing, and needs no network. It does not check that FILE is the newest
release: the programs that install and update refuse a lower release.

Exit status: 0 when the signature is valid; 1 otherwise, with the code
(release-signature-missing, release-signature-invalid or release-signer-not-allowed)
on the first line of standard error and the reason after it.

Example:
  onprem-ai-verify manifest.json --bundle manifest.json.sigstore.json \
    --identity https://onprem.ai/signing/release-updates
```

A small Go program, built with sigstore-go for `linux-amd64`, `linux-arm64` and
`darwin-arm64` in every release, with the trusted root built in. It reuses the
verification code of the model weights (`opaimodels/sigstore.go`), with the trusted root
moved to one place that both use.

- **`install.sh`** cannot check a Sigstore bundle with standard system tools. It downloads
  the verifier from the release and checks it against the SHA-256 for its target that the
  release wrote into the script. Without the pinned verifier, the script would trust
  programs that come from the record they are to check.
- **The control plane** checks in Python today. sigstore-python can not verify a
  certificate from a private certificate authority: it requires a certificate
  transparency proof that only Sigstore's public certificate authority gives. The
  backend image therefore carries the verifier and calls it.
- **Trust in the curl-piped script** still starts from HTTPS. The installation guide shows
  how to check `install.sh` against its bundle with cosign before running it.

## The publish workflow

After every upload of a version (a candidate, and on promotion the stable release, whose
record differs from the candidate's), `.github/workflows/publish.yml` asks the release
server to check the record against the uploaded files and to sign it, with the same
upload session as today. After promotion moves the install scripts, it asks for their
signatures. It then downloads every bundle and checks it with the verifier before it
reports green. The workflow never holds a signing key.

## Rollout

1. The release server signs every published release (outside this repository).
2. The workflow asks for the signatures (above). The verifier ships in the release.
3. **The checks warn.** Every program runs every check. A failed check is written to the
   program's output and to an error report, and the install or update goes on. A failure
   of the check itself (no verifier for the target, a failed verifier download, a crash
   of the verifier) also only warns.
4. **Mandatory is a separate decision,** with its preconditions in [#48](https://github.com/onprem-ai/platform/issues/48). Nothing
   in this proposal makes a check refuse.
5. `machine-e2e` covers: a first install and an update check the signature; a changed
   record and a record without a signature produce the warning and the error report, and
   the install or update still finishes.

## Compatibility

- **Older releases keep working.** The bundles are added files. Programs that do not
  know them ignore them, so an installed platform installs and updates as before.
- **No format changes.** The record, its digest file and the update API answer keep
  their form. Installed code cannot change, and the platform's readers must tolerate
  only new fields ([updates.md](../architecture/updates.md), "What more than one release
  reads is read tolerantly").
- **The first step is not checked.** An installation updates to the first release with the checks, with the
  program it has, which does not check. Every step after that is checked.
- **Rollback is not affected.** It goes back to the release already on the machine.
- **Mirrors** for installations without internet access should copy the `.sigstore.json`
  files beside the files they sign; without them they get the warning. The check needs no
  network.
- **An old installation keeps updating.** Its update path runs through intermediate
  releases, and every release stays offered. A check that cannot run only warns.
- **The trusted root ages.** Sigstore rotates the keys of its public log and timestamp
  authority, and a program that carries only the trusted root of its own release cannot
  check a release signed later. While the checks only warn, this costs a warning. Before
  they may refuse, programs need a way to take a newer trusted root ([#48](https://github.com/onprem-ai/platform/issues/48)).

## Documentation to change

- [release-and-distribution.md](../architecture/release-and-distribution.md): "Manifests
  are not signed" becomes the signature and the check order.
- [security-overview.md](../concepts/security-overview.md), "Supply chain", and
  `SECURITY.md`.
- The installation guides: checking `install.sh` with cosign, and the mirror files.

## The cold reads

Each by a fresh agent shown only the excerpt (two readers each, 2026-12-06).

| Excerpt | Reading | Verdict and change |
|---|---|---|
| `onprem-ai-verify --help`, first version (without the trusted root, exact-match and newest-release sentences) | Read-only, offline check that a file is what the named identity signed. Asked: where the trusted root comes from, whether the identity is an exact match or a pattern, whether an old signed file can be replayed, and how a script tells the three failures apart | Passes with gaps. The help now names the built-in trusted root, the exact match, that the newest release is checked by the installing programs, and that the code is the first line of standard error. |
| The three refusal codes with their meanings | Correct: a check before install or update that the record is signed by the onprem.ai identity. Asked: does it fail without network access, can a wrong clock break it, is there a bypass, and is the machine left half changed | Passes with gaps. Every refusal message now says that nothing changed, that the check needs no network and no local clock, and that there is no setting to skip it; the codes are classified as expected or unexpected with their fix. |

## Open decisions

| # | Decision | Recommendation |
|---|---|---|
| D1 | The verifier's program name | `onprem-ai-verify` |
| D2 | Does `onprem-ai-node` check again when the control plane gave the digest? | yes: it is cheap, and it stops a changed record even when the control plane is compromised |
| D3 | A setting to turn the release check off, as for model weights (`MODEL_STORAGE_VERIFY_SIGNATURES`) | none: a mirror carries the bundles, so no installation needs it |
| D4 | When the checks become mandatory | not here: [#48](https://github.com/onprem-ai/platform/issues/48) |
