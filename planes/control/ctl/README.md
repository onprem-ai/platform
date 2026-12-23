# onprem-ai-ctl

The control plane's command line: every command that acts on a control plane through
its admin API, as the person signed in with `login`, from any machine that reaches it.
The inference node's program is `onprem-ai-node` (`planes/inference/lifecycle-manager`); the
two share no commands and no code. The design is
[`docs/architecture/installation.md`](../../../docs/architecture/installation.md#two-programs-one-per-plane).

```sh
go build -o onprem-ai-ctl ./cmd/onprem-ai-ctl
./onprem-ai-ctl --help
```

## Commands

- `login CONTROL_PLANE_ADMIN_ADDRESS` and `logout`: sign in once with your own control
  plane API key, stored in `~/.config/onprem-ai/control-plane.json` (mode 0600).
  `--control-plane-ca-file PATH` names the certificate authority of a control plane with
  its own certificate; it is stored with the sign-in and read on every command.
- `api METHOD PATH [--data ...]`: any route of the control plane's API with the stored
  sign-in, as `gh api` does for GitHub: everything the control plane's pages do, within
  the key's scopes.
- `install`, `update`, `uninstall`, `doctor` and `join-token`: on the control plane's
  machine, as root, the control plane's own installation (`internal/controlplane`):
  install or repair it, update it with a rollback (the update job's image runs the same
  update as `update-job`), remove it keeping or removing its data, check it, and make a
  join token for an inference node on the same machine.
- `recovery show-sign-in | sign-in-link`, `api-key create --bypass-sign-in` and `api-key revoke`: on the
  control plane's machine, as root, the way back in when nobody can sign in and a control
  plane API key made there with nobody signing in. It runs the control plane's own `python -m control_plane.recovery`
  in the backend container of the installed stack (compose project
  `onprem-ai-control-plane` in `/opt/onprem-ai/control-plane`) and passes its arguments
  and answer through unchanged, so the control plane validates them and writes the
  audit log.
- `error-reports list` and `export`: the reports of this program's own defects.
- `version`: the compiled-in release, a copy of `VERSION.toml` that `release/release.sh`
  bumps and `internal/version` checks.

## Error reports

A defect (a panic: nothing the person did, nothing they can change) becomes one error
report (`internal/errorreports`): a package directory with a `manifest.json` in the
contract's `ErrorReport` names and the complete stack trace, redacted. It is kept in the
person's own state directory (`~/.local/state/onprem-ai/error-reports/`, `$XDG_STATE_HOME`
when set; `~/Library/Application Support/onprem-ai/error-reports/` on macOS) and, when the
person is signed in, handed to that control plane with `POST
/api/v1/error-reports/submit` as `ERROR_REPORT_PLANE_CLI_CTL`, where it names the person
whose key it used and shows under Error reports as `onprem-ai-cli-ctl`. The same defect
again within a minute counts into the same report. The error line names the report id,
where it went, and `onprem-ai-ctl error-reports export ID`, which writes it as one zip
into the current directory for support.

Every failure the person can fix (a refused key, an unreachable control plane, a missing
directory) is printed with its reason and next step and writes no report: nothing broke,
and the control plane's own report of a refused request carries its own id in the reason.

## Gates

`dev/gates.sh go-test` and `dev/gates.sh go-quality` cover this module with the others;
CI runs it as the `control-plane-cli` job of `component-tests.yml`.
