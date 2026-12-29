// `onprem-ai-ctl login` and `logout`: the one sign-in every command that acts
// on a control plane through its admin API uses
// (docs/architecture/installation.md, Two programs, one per plane).
//
// `login` checks the address and the person's control plane API key against
// the control plane (GET /api/auth/me) and stores both in a file only that
// person can read; every other command reads it. On an inference node the
// address defaults to the control plane's admin address from the node's
// desired state, which the running inference node reports on its loopback
// /version endpoint; the node never dials it, and it may not be reachable from
// here, which the commands say plainly.
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
)

const controlPlaneLoginUsage = `Usage: onprem-ai-ctl login CONTROL_PLANE_ADMIN_ADDRESS [--control-plane-ca-file PATH]

  Sign in to a control plane with a control plane API key, for every
  'onprem-ai-ctl' command after it. CONTROL_PLANE_ADMIN_ADDRESS is the address
  you open the control plane's pages at, for example https://10.0.4.10:3443
  (https:// may be left out).

  Asks for the control plane API key (create one under Settings → MCP access;
  it acts as your account) without showing it, or reads it from standard input
  when that is not a terminal. Checks it against the control plane, then stores
  the address and the key in ~/.config/onprem-ai/control-plane.json, readable
  only by you, and prints the account the key acts as. A successful login
  replaces an earlier sign-in; a key the control plane refuses is not stored,
  and the earlier sign-in stays. The sign-in belongs to the account running the
  command: run it without sudo, as the person whose key it is.

Options:
  --control-plane-ca-file PATH
      A PEM file of certificate authorities to trust for this control plane,
      beside this machine's own, for a control plane whose certificate this
      machine does not trust yet (download its root certificate under
      Configuration → Security → Certificates). The path is stored with the
      sign-in, and every command reads the file again; a new login without it
      trusts this machine's own authorities only.
`

// controlPlaneCredentials is the stored sign-in.
type controlPlaneCredentials struct {
	ControlPlaneURL string `json:"control_plane_url"`
	APIKey          string `json:"control_plane_api_key"`
	// ControlPlaneCAFile is the certificate authority file trusted for this
	// control plane, beside the system's (--control-plane-ca-file); empty when
	// the system's are enough.
	ControlPlaneCAFile string `json:"ca_file,omitempty"`
}

// controlPlaneEnvironmentValues is everything the admin-API commands
// read from outside their arguments; the tests replace each.
type controlPlaneEnvironmentValues struct {
	// credentialsPath is where the sign-in is stored.
	credentialsPath string
	getenv          func(string) string
	// isSet says whether a variable is there, also an empty one; nil asks getenv.
	isSet func(string) bool
	// transport replaces the HTTP transport in tests; nil uses the real one.
	transport http.RoundTripper
	// stdinIsTerminal says whether a person can answer on standard input.
	stdinIsTerminal bool
	// readSecret reads the key without echoing it, from a terminal.
	readSecret func() (string, error)
	// errorReports answers where this program keeps its error reports.
	errorReports func() (errorreports.Store, error)
	// machine is what the commands acting on this machine's control plane use.
	machine machineEnvironment
	// machineFacts replaces the machine's facts of a failure's Context line
	// in tests; nil reads this machine.
	machineFacts func() []machineFact
}

// facts are the machine's facts of a failure's Context line.
func (e controlPlaneEnvironmentValues) facts() []machineFact {
	if e.machineFacts != nil {
		return e.machineFacts()
	}
	return machineFacts()
}

// httpClient is the client for the distribution service: the run's forward
// proxy applied to its transport, so this program's downloads take the proxy
// it saves in .env, never the shell's HTTPS_PROXY by accident,
// and the machine's own certificate authorities trusted beside the system's,
// as the install's proxy check trusts them; the test transport
// when one is set.
func (e controlPlaneEnvironmentValues) httpClient(outboundProxy *controlplane.OutboundProxy) *http.Client {
	if e.transport != nil {
		return &http.Client{Transport: e.transport, Timeout: 30 * time.Minute}
	}
	// A file of the folder that cannot be used is named with its reason before
	// a download fails on the certificate it would have trusted.
	folder := e.machine.machine.Path(e.machine.layout.TrustedCertificateAuthoritiesDirectory())
	logRefusal := func(format string, arguments ...any) { fmt.Fprintf(os.Stderr, format, arguments...) }
	return outboundProxy.HTTPClient(30*time.Minute, controlplane.TrustPool(folder, logRefusal))
}

func controlPlaneEnvironment() controlPlaneEnvironmentValues {
	configDirectory, err := os.UserConfigDir()
	if err != nil {
		configDirectory = filepath.Join(os.Getenv("HOME"), ".config")
	}
	isTerminal := term.IsTerminal(int(os.Stdin.Fd())) //nolint:gosec // a file descriptor fits an int
	return controlPlaneEnvironmentValues{
		credentialsPath: filepath.Join(configDirectory, "onprem-ai", "control-plane.json"),
		getenv:          os.Getenv,
		isSet:           func(name string) bool { _, set := os.LookupEnv(name); return set },
		stdinIsTerminal: isTerminal,
		readSecret: func() (string, error) {
			secret, err := term.ReadPassword(int(os.Stdin.Fd())) //nolint:gosec // a file descriptor fits an int
			return string(secret), err
		},
		errorReports: errorreports.DefaultStore,
		machine:      defaultMachineEnvironment(),
	}
}

// runLoginCommand runs `onprem-ai-ctl login CONTROL_PLANE_ADMIN_ADDRESS
// [--control-plane-ca-file PATH]`; the address and the flag in either order.
func runLoginCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdin io.Reader, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl login", flag.ContinueOnError)
	caFile := flags.String("control-plane-ca-file", "", "")
	var positional []string
	for len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		positional, args = append(positional, args[0]), args[1:]
	}
	if code, proceed := parseLoginFlags(flags, args, stdout, stderr); !proceed {
		return code
	}
	positional = append(positional, flags.Args()...)
	if len(positional) > 1 {
		_, _ = fmt.Fprintf(stderr, "Unexpected arguments %v: name one CONTROL_PLANE_ADMIN_ADDRESS.\n\n%s", positional[1:], controlPlaneLoginUsage)
		return 2
	}
	address := ""
	if len(positional) == 1 {
		address = positional[0]
	}
	return commandResult(controlPlaneLogin(ctx, address, *caFile, environment, stdin, stdout), stderr)
}

// parseLoginFlags parses login's flags, answering the exit code to return when
// it should stop (0 for --help, 2 for a usage error).
func parseLoginFlags(flags *flag.FlagSet, args []string, stdout, stderr io.Writer) (int, bool) {
	flags.SetOutput(stderr)
	flags.Usage = func() { _, _ = fmt.Fprint(stdout, controlPlaneLoginUsage) }
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		_, _ = fmt.Fprint(stderr, controlPlaneLoginUsage)
		return 2, false
	}
	return 0, true
}

// commandResult prints an expected failure's reason and answers the exit code.
func commandResult(err error, stderr io.Writer) int {
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "\nError: %v\n", err)
		return 1
	}
	return 0
}

// normalizedControlPlaneURL is an https address with no path, or the reason.
func normalizedControlPlaneURL(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") || (parsed.Path != "" && parsed.Path != "/") {
		return "", fmt.Errorf("%q is not a control plane admin address such as https://10.0.4.10:3443 (the address you open its pages at)", raw)
	}
	return parsed.Scheme + "://" + parsed.Host, nil
}

func controlPlaneLogin(ctx context.Context, addressArgument, caFile string, environment controlPlaneEnvironmentValues, stdin io.Reader, stdout io.Writer) error {
	if value := environment.getenv("CONTROL_PLANE_CA_FILE"); value != "" {
		return fmt.Errorf("the variable CONTROL_PLANE_CA_FILE is no longer read: unset it and name the file with "+
			"onprem-ai-ctl login --control-plane-ca-file %s. Nothing was changed", value)
	}
	if addressArgument == "" {
		return errors.New("name the control plane's admin address, for example: onprem-ai-ctl login https://10.0.4.10:3443 " +
			"(the address you open its pages at)")
	}
	controlPlaneURL, err := normalizedControlPlaneURL(addressArgument)
	if err != nil {
		return err
	}
	var key string
	if environment.stdinIsTerminal {
		_, _ = fmt.Fprint(stdout, "Control plane API key (create one under Settings → MCP access): ")
		key, err = environment.readSecret()
		_, _ = fmt.Fprintln(stdout)
	} else {
		key, err = bufio.NewReader(stdin).ReadString('\n')
		if errors.Is(err, io.EOF) {
			err = nil
		}
	}
	if err != nil {
		return fmt.Errorf("could not read the control plane API key: %w", err)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return errors.New("no control plane API key was given; create one under Settings → MCP access and paste it")
	}
	if caFile != "" {
		absolute, err := filepath.Abs(caFile)
		if err != nil {
			return fmt.Errorf("could not resolve --control-plane-ca-file %s: %w", caFile, err)
		}
		caFile = absolute
	}
	credentials := controlPlaneCredentials{ControlPlaneURL: controlPlaneURL, APIKey: key, ControlPlaneCAFile: caFile}
	client, err := controlPlaneHTTPClient(credentials, environment.transport)
	if err != nil {
		return err
	}
	account, err := controlPlaneAccount(ctx, client, credentials)
	if err != nil {
		return err
	}
	if err := storeControlPlaneCredentials(environment.credentialsPath, credentials); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "Signed in to %s as %s. Stored in %s.\n", controlPlaneURL, account, environment.credentialsPath)
	return nil
}

func controlPlaneLogout(environment controlPlaneEnvironmentValues, stdout io.Writer) error {
	err := os.Remove(environment.credentialsPath)
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(stdout, "Signed out: removed %s. The key itself still works until you revoke it under Settings → MCP access.\n", environment.credentialsPath)
		return nil
	case errors.Is(err, os.ErrNotExist):
		_, _ = fmt.Fprintln(stdout, "Not signed in: nothing to remove.")
		return nil
	default:
		return fmt.Errorf("could not remove the stored sign-in %s: %w", environment.credentialsPath, err)
	}
}

// controlPlaneAccount checks the key against the control plane and answers
// the account it acts as.
func controlPlaneAccount(ctx context.Context, client *http.Client, credentials controlPlaneCredentials) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, credentials.ControlPlaneURL+"/api/auth/me", nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+credentials.APIKey)
	response, err := client.Do(request)
	if err != nil {
		return "", controlPlaneUnreachable(credentials.ControlPlaneURL, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", controlPlaneRefusal("/api/auth/me", response)
	}
	var account struct {
		Username string `json:"username"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&account); err != nil || account.Username == "" {
		return "", fmt.Errorf("%s answered /api/auth/me without an account; is it an onprem.ai control plane's admin address?", credentials.ControlPlaneURL)
	}
	return account.Username, nil
}

// controlPlaneUnreachable is the operator's reading of a failed connection:
// where, why, and from where to run the command instead.
func controlPlaneUnreachable(controlPlaneURL string, err error) error {
	var certificateError *tls.CertificateVerificationError
	if errors.As(err, &certificateError) {
		return fmt.Errorf("this machine does not trust the certificate of the control plane at %s (%v). Download its certificate authority under "+
			"Configuration → Security → Certificates, and run onprem-ai-ctl login %s --control-plane-ca-file PATH with that file", controlPlaneURL, certificateError.Err, controlPlaneURL)
	}
	return fmt.Errorf("this machine cannot reach the control plane's admin API at %s (%w). Check the address (the one you open the control "+
		"plane's pages at), or run the command from a machine that reaches it, for example the one you use the browser on", controlPlaneURL, err)
}

func storeControlPlaneCredentials(path string, credentials controlPlaneCredentials) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("could not create %s for the sign-in: %w", filepath.Dir(path), err)
	}
	// Storing the key is this file's purpose, as `gh auth login` stores its token:
	// written 0600 in the person's own configuration directory, never printed.
	content, err := json.MarshalIndent(credentials, "", "  ") //nolint:gosec // G117: the sign-in file holds the person's own key by design, mode 0600
	if err != nil {
		return err
	}
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, append(content, '\n'), 0o600); err != nil {
		return fmt.Errorf("could not store the sign-in in %s: %w", path, err)
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return fmt.Errorf("could not store the sign-in in %s: %w", path, err)
	}
	return nil
}

// loadControlPlaneCredentials is the stored sign-in, or the step that makes one.
func loadControlPlaneCredentials(path string) (controlPlaneCredentials, error) {
	content, err := os.ReadFile(path) //nolint:gosec // the sign-in file of the person running the command
	if errors.Is(err, os.ErrNotExist) {
		return controlPlaneCredentials{}, errors.New("not signed in to a control plane: run onprem-ai-ctl login first")
	}
	if err != nil {
		return controlPlaneCredentials{}, fmt.Errorf("could not read the stored sign-in %s: %w", path, err)
	}
	var credentials controlPlaneCredentials
	if err := json.Unmarshal(content, &credentials); err != nil || credentials.ControlPlaneURL == "" || credentials.APIKey == "" {
		return controlPlaneCredentials{}, fmt.Errorf("the stored sign-in %s cannot be read; run onprem-ai-ctl login again", path)
	}
	return credentials, nil
}

// controlPlaneHTTPClient trusts the system's certificate authorities plus the
// sign-in's CA file; a test transport replaces both.
func controlPlaneHTTPClient(credentials controlPlaneCredentials, transport http.RoundTripper) (*http.Client, error) {
	if transport != nil {
		return &http.Client{Transport: transport, Timeout: 5 * time.Minute}, nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if credentials.ControlPlaneCAFile != "" {
		pem, err := os.ReadFile(credentials.ControlPlaneCAFile) //nolint:gosec // the certificate authority file the person named
		if err != nil {
			return nil, fmt.Errorf("cannot read the certificate authority file %s (--control-plane-ca-file of the sign-in): %w. "+
				"Restore the file, or run onprem-ai-ctl login again with --control-plane-ca-file naming its new place", credentials.ControlPlaneCAFile, err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("the certificate authority file %s (--control-plane-ca-file of the sign-in) holds no PEM certificate", credentials.ControlPlaneCAFile)
		}
	}
	return &http.Client{
		Timeout:   5 * time.Minute,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}},
	}, nil
}
