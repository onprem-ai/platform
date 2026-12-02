// `onprem-ai-ctl api`: any route of the control plane's API, with the
// stored sign-in, the way `gh api` reaches GitHub's. Everything a person can do
// in the browser is a route, so this one command makes all of it possible from a
// shell or a script without a subcommand per route; what the key may do is its
// scopes' decision, answered by the control plane.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

const controlPlaneAPIUsage = `Usage: onprem-ai-ctl api METHOD PATH [--data JSON | --data @FILE | --data -]
       PATH starts with /api/, for example /api/v1/users/list

  Send one request to the control plane's API as the control plane API key you
  signed in with ('onprem-ai-ctl login', stored in
  ~/.config/onprem-ai/control-plane.json), and print its answer. Every page of the
  control plane is built on these routes, so this reaches everything the pages do,
  within what that key's scopes allow. Every change is recorded in the control
  plane's audit log under the key.

  METHOD is GET, POST, PUT or DELETE. PATH starts with /api/ and may carry a query;
  quote a PATH with ? or & so the shell passes it whole, for example
  "/api/v1/control-plane/api-keys/list?include_revoked=true". The routes and their
  bodies are listed in the control plane's API reference (Documentation) and by its
  MCP endpoint's describe_operation.

  --data   the request body, JSON: given inline, read from FILE with @FILE, or
           read from standard input with -. Sent with Content-Type
           application/json. A body that is not JSON is refused before anything
           is sent.

  The answer is printed to standard output, JSON indented. A route that changes
  something changes it at once: there is no confirmation and no dry run, as in the
  API (routes that offer a dry run take it in their body). An answer that reveals a
  secret prints it, so mind where the output goes.

Exit codes:
  0  the control plane answered 2xx
  1  it refused (any other status): its reason and, when it wrote one, its error
     report id go to standard error; or it could not be reached, or you are not
     signed in
  2  the command itself is wrong (method, path, body); nothing was sent

Examples:
  onprem-ai-ctl api GET /api/v1/users/list
  onprem-ai-ctl api POST /api/v1/env-files/reveal --data '{"env_file_version_id": "..."}'
`

// controlPlaneAPIMethods are the methods the control plane's routes use.
var controlPlaneAPIMethods = map[string]bool{
	http.MethodGet: true, http.MethodPost: true, http.MethodPut: true, http.MethodDelete: true,
}

type controlPlaneAPIRequest struct {
	method string
	path   string
	body   []byte
}

func parseControlPlaneAPIRequest(args []string, stdin io.Reader, output io.Writer) (controlPlaneAPIRequest, error) {
	flags := flag.NewFlagSet("onprem-ai-ctl api", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.Usage = func() { _, _ = fmt.Fprint(output, controlPlaneAPIUsage) }
	data := flags.String("data", "", "the request body, JSON; @FILE reads a file, - reads standard input")
	// METHOD and PATH come first; the flags after them.
	if len(args) > 0 && (args[0] == "--help" || args[0] == "-h") {
		flags.Usage()
		return controlPlaneAPIRequest{}, flag.ErrHelp
	}
	if len(args) < 2 {
		return controlPlaneAPIRequest{}, errors.New("name the METHOD and the PATH, for example: onprem-ai-ctl api GET /api/v1/inference-nodes/list")
	}
	if err := flags.Parse(args[2:]); err != nil {
		return controlPlaneAPIRequest{}, err
	}
	if flags.NArg() > 0 {
		return controlPlaneAPIRequest{}, fmt.Errorf("unexpected argument %q: the body goes in --data", flags.Arg(0))
	}
	method := strings.ToUpper(args[0])
	if !controlPlaneAPIMethods[method] {
		return controlPlaneAPIRequest{}, fmt.Errorf("%q is not a method the control plane's routes use: GET, POST, PUT or DELETE", args[0])
	}
	path := args[1]
	if !strings.HasPrefix(path, "/api/") {
		return controlPlaneAPIRequest{}, fmt.Errorf("%q is not a path of the control plane's API: it starts with /api/, for example /api/v1/inference-nodes/list (the address comes from your sign-in)", path)
	}
	request := controlPlaneAPIRequest{method: method, path: path}
	switch {
	case *data == "":
	case *data == "-":
		body, err := io.ReadAll(io.LimitReader(stdin, 64<<20))
		if err != nil {
			return controlPlaneAPIRequest{}, fmt.Errorf("could not read the body from standard input: %w", err)
		}
		request.body = body
	case strings.HasPrefix(*data, "@"):
		body, err := os.ReadFile(strings.TrimPrefix(*data, "@")) //nolint:gosec // the body file the person named
		if err != nil {
			return controlPlaneAPIRequest{}, fmt.Errorf("could not read the body file %s: %w", strings.TrimPrefix(*data, "@"), err)
		}
		request.body = body
	default:
		request.body = []byte(*data)
	}
	if request.body != nil && !json.Valid(request.body) {
		return controlPlaneAPIRequest{}, errors.New("the body given with --data is not JSON; nothing was sent")
	}
	return request, nil
}

func runControlPlaneAPICommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdin io.Reader, stdout, stderr io.Writer) int {
	request, err := parseControlPlaneAPIRequest(args, stdin, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "\nError: %v\n", err)
		return 2
	}
	credentials, err := loadControlPlaneCredentials(environment.credentialsPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "\nError: %v\n", err)
		return 1
	}
	if err := sendControlPlaneAPIRequest(ctx, credentials, environment.transport, request, stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "\nError: %v\n", err)
		return 1
	}
	return 0
}

func sendControlPlaneAPIRequest(ctx context.Context, credentials controlPlaneCredentials, transport http.RoundTripper, request controlPlaneAPIRequest, stdout io.Writer) error {
	client, err := controlPlaneHTTPClient(credentials, transport)
	if err != nil {
		return err
	}
	var body io.Reader
	if request.body != nil {
		body = bytes.NewReader(request.body)
	}
	httpRequest, err := http.NewRequestWithContext(ctx, request.method, credentials.ControlPlaneURL+request.path, body)
	if err != nil {
		return fmt.Errorf("could not build the request %s %s: %w", request.method, request.path, err)
	}
	httpRequest.Header.Set("Authorization", "Bearer "+credentials.APIKey)
	httpRequest.Header.Set("Accept", "application/json")
	if request.body != nil {
		httpRequest.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(httpRequest)
	if err != nil {
		return controlPlaneUnreachable(credentials.ControlPlaneURL, err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return controlPlaneRefusal(request.path, response)
	}
	answer, err := io.ReadAll(io.LimitReader(response.Body, 256<<20))
	if err != nil {
		return fmt.Errorf("the control plane's answer to %s %s could not be read: %w", request.method, request.path, err)
	}
	if len(bytes.TrimSpace(answer)) == 0 {
		return nil
	}
	var indented bytes.Buffer
	if json.Indent(&indented, answer, "", "  ") == nil {
		answer = indented.Bytes()
	}
	_, err = fmt.Fprintln(stdout, string(answer))
	return err
}

// controlPlaneRefusal turns a control plane error answer into the error the
// operator reads: the status, the control plane's own reason, and the error
// report id when one was written.
func controlPlaneRefusal(path string, response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10)) //nolint:errcheck // a short read still leaves the status to report
	var answer struct {
		Detail        any    `json:"detail"`
		ErrorReportID string `json:"error_report_id"`
	}
	reason := strings.TrimSpace(string(body))
	if json.Unmarshal(body, &answer) == nil && answer.Detail != nil {
		if text, ok := answer.Detail.(string); ok {
			reason = text
		} else if encoded, err := json.Marshal(answer.Detail); err == nil {
			reason = string(encoded)
		}
	}
	message := fmt.Sprintf("the control plane refused %s (HTTP %d): %s", path, response.StatusCode, reason)
	if answer.ErrorReportID != "" {
		message += fmt.Sprintf(" (error report %s)", answer.ErrorReportID)
	}
	return errors.New(message)
}
