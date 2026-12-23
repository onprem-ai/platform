// `onprem-ai-ctl recovery`, `onprem-ai-ctl api-key create --bypass-sign-in` and
// `onprem-ai-ctl api-key revoke`:
// the control plane machine's own way in when nobody can sign in, and its way
// to a control plane API key with nobody signing in.
//
// The work is the control plane's own `python -m control_plane.recovery`, run
// in the control plane's backend container through the stack's compose
// project; these commands find the stack and run it, and pass their arguments
// and its answer through unchanged, so the control plane stays the one place
// that validates them and decides what is printed, and its --help says the
// same words. Only root on the machine reaches it: it needs Docker on this
// machine.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
)

const recoveryUsage = `Usage:
  onprem-ai-ctl recovery show-sign-in
  onprem-ai-ctl recovery sign-in-link (--username NAME | --create-administrator NAME)
                                      [--control-plane-admin-address HOST[:PORT]]

  Get back into the control plane from the machine it runs on when nobody can
  sign in: single sign-on is the only login method and the identity provider is
  down, or every administrator's password is lost. Run it on the control
  plane's machine, as root (or as a user Docker lets reach the control plane's
  containers: that is the same power). The control plane's audit log records
  every link and administrator it makes. To make a control plane API key on
  this machine, see onprem-ai-ctl api-key create --bypass-sign-in.

  'show-sign-in' only reads: it prints the sign-in settings in effect and the
  administrators.

  'sign-in-link' prints a link that signs in as the account, usable once and
  within 15 minutes, without a password and whatever the sign-in settings say.
    --username NAME            an existing account
    --create-administrator NAME
                               first create a local administrator named NAME.
                               A name an account already has is refused: use
                               --username for it. The new account has no
                               password until one is set: with Change my
                               password in the account menu after signing in,
                               or by an administrator with Set password under
                               Configuration → Access → Users. Deactivate it
                               there when it is no longer needed.
    --control-plane-admin-address HOST[:PORT]
                               the address you open the control plane's pages
                               at; PORT is this machine's admin port when left
                               out. With it the link is printed whole; without
                               it, as the path to append to that address.
                               Nothing is sent to it.
  Treat the printed link as a password: it lands in the terminal's scrollback.

  'onprem-ai-ctl recovery COMMAND --help' shows the control plane's own help
  for one command.
`

// recoveryCommands are the control plane's recovery commands, passed through.
var recoveryCommands = []string{"show-sign-in", "sign-in-link"}

const apiKeyUsage = `Usage:
  onprem-ai-ctl api-key create --bypass-sign-in (--username NAME | --create-administrator NAME)
                               --name KEY_NAME [--scope SCOPE]...
                               [--lifetime-days N | --never-expires]
  onprem-ai-ctl api-key revoke (--username NAME --name KEY_NAME | --id ID)

  'create' and 'revoke' both run on the control plane's machine, as root.

  'create': make a control plane API key on the control plane's machine, as root, without
  signing in, and print it once, alone on standard output, so a script captures
  it with $(...). --bypass-sign-in is required: it says that this command skips
  signing in, which is why only root on this machine can run it (or a user
  Docker lets reach the control plane's containers: that is the same power).

  The key is an ordinary control plane API key. It acts as the account, with
  the account's rights on the control plane's API and MCP, except the
  privileged ones (making keys, revealing stored secrets, managing accounts and
  sign-in, changing model catalogs): the same as a key made under Settings → MCP
  access with the default scope; --scope names the privileged ones it needs as
  well. It works from any machine that reaches the control plane's admin
  address, for example with onprem-ai-ctl login. The control plane's audit log
  records the key's creation and names the key for everything it does. The
  command that revokes the key is printed on standard error beside it.

  'revoke': stop a key from working, from its next request on. This cannot be
  undone; the key stays listed as revoked, and the audit log records it. It
  revokes any account's key, however it was made.

Options of create:
  --username NAME             the account the key acts as, an existing one
  --create-administrator NAME first create a local administrator named NAME;
                              the key acts as it. A name an account already
                              has is refused: use --username for it. The new
                              account has no password until an administrator
                              sets one with Set password under Configuration →
                              Access → Users.
  --name KEY_NAME             the key's name, unique among the account's keys:
                              name it after the script or agent that uses it.
                              Lowercase letters, digits and hyphens.
  --scope SCOPE               what the key may use, once per scope; never more
                              than the account's roles allow. all-of-account
                              (the default with no --scope) is everything but
                              the privileged permissions, which the key reaches
                              only when named: --scope all-of-account
                              --scope model-catalog:write lets a script push
                              catalogs.
  --lifetime-days N           how many days the key works, 1 to 3650 (30 when
                              left out)
  --never-expires             the key works until it is revoked

  Treat the printed key as a password: it lands in the terminal's scrollback
  unless a script captures it.

Options of revoke:
  --username NAME --name KEY_NAME
                              the key, by its account and its name
  --id ID                     the key, by its id
`

// runRecoveryCommand runs `onprem-ai-ctl recovery …`.
func runRecoveryCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, recoveryUsage)
		return 2
	}
	if args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		_, _ = fmt.Fprint(stdout, recoveryUsage)
		return 0
	}
	if refusal := removedCommandRefusal(append([]string{"recovery"}, args...)); refusal != "" {
		_, _ = fmt.Fprintf(stderr, "%s\n\n%s", refusal, recoveryUsage)
		return 2
	}
	if !slices.Contains(recoveryCommands, args[0]) {
		_, _ = fmt.Fprintf(stderr, "Unknown recovery command %q.\n\n", args[0])
		_, _ = fmt.Fprint(stderr, recoveryUsage)
		return 2
	}
	if args[0] == "sign-in-link" && refuseRemovedFlags("recovery sign-in-link", args[1:], recoverySignInLinkRemovedFlags, stderr) {
		_, _ = fmt.Fprint(stderr, "\n"+recoveryUsage)
		return 2
	}
	return runInControlPlane(ctx, "onprem-ai-ctl recovery", args, environment, stdin, stdout, stderr)
}

// runAPIKeyCommand runs `onprem-ai-ctl api-key create --bypass-sign-in …` and
// `onprem-ai-ctl api-key revoke …`. Keys are listed under Settings → MCP access,
// or with onprem-ai-ctl api.
func runAPIKeyCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, apiKeyUsage)
		return 2
	}
	if args[0] == "help" || args[0] == "--help" || args[0] == "-h" || wantsHelp(args[1:]) {
		_, _ = fmt.Fprint(stdout, apiKeyUsage)
		return 0
	}
	if args[0] == "revoke" {
		return runInControlPlane(ctx, "onprem-ai-ctl api-key revoke", append([]string{"api-key"}, args...), environment, stdin, stdout, stderr)
	}
	if args[0] != "create" {
		_, _ = fmt.Fprintf(stderr, "Unknown api-key command %q: the commands are api-key create --bypass-sign-in and api-key revoke.\n\n%s", args[0], apiKeyUsage)
		return 2
	}
	if !slices.Contains(args[1:], "--bypass-sign-in") {
		_, _ = fmt.Fprintf(stderr, "Error: onprem-ai-ctl api-key create needs --bypass-sign-in: it makes the key on this machine "+
			"without signing in. To make a key while signed in, use Settings → MCP access, or "+
			"onprem-ai-ctl api POST /api/v1/control-plane/api-keys/create. Nothing was changed.\n\n%s", apiKeyUsage)
		return 2
	}
	return runInControlPlane(ctx, "onprem-ai-ctl api-key create", append([]string{"api-key"}, args...), environment, stdin, stdout, stderr)
}

// wantsHelp says whether the arguments ask for help.
func wantsHelp(args []string) bool {
	return slices.Contains(args, "--help") || slices.Contains(args, "-h")
}

// runInControlPlane runs `python -m control_plane.recovery ARGUMENTS` in the
// backend container of the control plane installed here, with the person's
// terminal attached, and answers its exit code.
func runInControlPlane(ctx context.Context, command string, args []string, environment controlPlaneEnvironmentValues, stdin io.Reader, stdout, stderr io.Writer) int {
	directory := environment.machine.layout.Directory
	if directory == "" {
		_, _ = fmt.Fprintf(stderr, "\nError: %s runs on the control plane's own machine, and there is no control plane installation for %s.\n", command, runtime.GOOS)
		return 1
	}
	if _, err := os.Stat(filepath.Join(directory, "compose.yaml")); err != nil {
		_, _ = fmt.Fprintf(stderr, "\nError: no control plane is installed on this machine (%s has no compose.yaml: %v). Run %s on the machine the control plane runs on.\n", directory, err, command)
		return 1
	}
	code, err := environment.machine.stackOn(false).ExecAttached(ctx, "backend",
		append([]string{"python", "-m", "control_plane.recovery"}, args...), stdin, stdout, stderr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "\nError: could not run the container engine to reach the control plane in %s (%v). Run %s as root on the control plane's machine, where its container engine runs it.\n", directory, err, command)
		return 1
	}
	return code
}
