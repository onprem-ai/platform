// The container-admission-control: one small program that is the only thing
// on a machine holding its Docker socket, per the recorded design (the README
// beside this file). Its -policy flag names which of its two policies it runs,
// and has no default, so every start line says which:
//
//   - inference-node: on an inference node, as root, it listens on its own
//     unix socket handed to the service account's group (the account never
//     joins the docker group, which grants effective root), forwards only the
//     Docker operations its allowlist names (containers and images, never the
//     daemon's own administration), and checks every container and network
//     it creates field by field (admission.go).
//   - control-plane: in the control plane's compose stack, it creates, starts
//     and reads update-jobs and nothing else (updatejob.go).
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"os/user"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/readergroup"
)

func main() {
	listenFlag := flag.String("listen", "/run/onprem-ai/container-admission-control.sock",
		"the unix socket this program listens on (it creates the socket and never follows a link), or host:port for a TCP listener (control-plane policy only)")
	socketGroupFlag := flag.String("socket-group", "onprem-ai",
		"the inference node's service account, used twice: members of its group may reach this program's socket, and a container may mount only files the account owns")
	dockerFlag := flag.String("docker-socket", "/var/run/docker.sock",
		"the machine's Docker socket, which this program alone holds")
	policyFlag := flag.String("policy", "",
		"required, no default (the program refuses to start without it): the policy this program enforces, inference-node (an allowlist of the inference node's Docker operations, every container it creates checked field by field: no privileges, added capabilities, host namespaces or host mounts) or control-plane (update-jobs only)")
	answerTimeoutFlag := flag.Duration("docker-answer-timeout", 5*time.Minute,
		"how long Docker may take to start answering one request; once it answers, the answer streams for as long as the caller reads it (an image pull, a followed log)")
	updateJobRepositoryFlag := flag.String("update-job-repository",
		"platform.registry.onprem.ai/platform/control-plane/update-job",
		"control-plane policy only: the one repository an update-job image may come from")
	installDirectoryFlag := flag.String("install-directory", "/opt/onprem-ai/control-plane",
		"control-plane policy only: the control plane's install directory on the host, mounted into the update-job")
	dataDirectoryFlag := flag.String("data-directory", "/var/lib/onprem-ai/control-plane",
		"control-plane policy only: the control plane's data folder on the host, mounted into the update-job")
	configDirectoryFlag := flag.String("config-directory", "/etc/onprem-ai",
		"control-plane policy only: the platform's folder of the administrator's files on the host, mounted read-only into the update-job")
	softwareReleaseFlag := flag.String("software-release-url", "https://get.onprem.ai",
		"control-plane policy only: the distribution service the update-job reads its release from")
	dockerHostPathFlag := flag.String("docker-socket-host-path", "",
		"control-plane policy only: where the container engine's socket is on the host, which the update-job mounts (Docker's /var/run/docker.sock, or Podman's /run/podman/podman.sock); empty is -docker-socket, for a program that runs on the host")
	containerEngineFlag := flag.String("container-engine", "",
		"inference-node policy only: the engine behind -docker-socket, docker or podman. Before it forwards an image pull, this program writes the trusted certificate authorities of /etc/onprem-ai/trusted-certificate-authorities into that engine's certs.d file for the image's registry; empty writes none. On podman it also gives the engine a replica container's seccomp filter as a file beside -listen, since Podman reads a filter only from a file")
	logMaxSizeFlag := flag.String("update-job-log-max-size", "50m",
		"control-plane policy only: the size of one file of the update-job's log, kept in up to 3 files; the control plane's services get the same size (onprem-ai-ctl writes CONTAINER_LOG_MAX_SIZE: 50m on Docker, 150m on Podman, whose log driver keeps one file)")
	extraHostsFlag := flag.String("update-job-extra-hosts", "",
		"control-plane policy only: comma-separated name:address host entries the update-job gets, as the control plane's services do")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := checkPolicy(*policyFlag); err != nil {
		logger.Error("could not start the container admission control", "error", err.Error())
		os.Exit(2)
	}
	var handler http.Handler
	switch *policyFlag {
	case policyControlPlane:
		extraHosts, err := ParseExtraHosts(*extraHostsFlag)
		if err != nil {
			logger.Error("could not start the container admission control", "error", err.Error())
			os.Exit(2)
		}
		httpsProxy, noProxy, err := proxyFromEnvironment(os.Getenv)
		if err != nil {
			logger.Error("could not start the container admission control", "error", err.Error())
			os.Exit(2)
		}
		handler = &updateJobHandler{
			configuration: updateJobConfiguration{
				ImageRepository:    *updateJobRepositoryFlag,
				InstallDirectory:   *installDirectoryFlag,
				DataDirectory:      *dataDirectoryFlag,
				ConfigDirectory:    *configDirectoryFlag,
				DockerSocket:       socketOnHost(*dockerHostPathFlag, *dockerFlag),
				SoftwareReleaseURL: *softwareReleaseFlag,
				ExtraHosts:         extraHosts,
				LogMaxSize:         *logMaxSizeFlag,
				// The operator's forward proxy, which this service's own
				// environment carries (the compose stack reads .env's
				// HTTPS_PROXY and NO_PROXY into it), handed on to
				// every update-job this proxy creates. Empty means no proxy.
				HTTPSProxy: httpsProxy,
				NoProxy:    noProxy,
			},
			docker:        unixSocketClient(*dockerFlag, *answerTimeoutFlag),
			dockerBaseURL: "http://docker.invalid",
			logger:        logger,
		}
	default:
		allowed := inferenceNodeAllowlist
		// The inference node's service account shares the socket group's
		// name: the account whose files a container may mount.
		account, err := user.Lookup(*socketGroupFlag)
		if err != nil {
			logger.Error("could not start the container admission control: the inference node's service account does not exist",
				"account", *socketGroupFlag, "error", err.Error())
			os.Exit(2)
		}
		serviceAccountUID, err := strconv.Atoi(account.Uid)
		if err != nil {
			logger.Error("could not start the container admission control: the service account's user id is not a number",
				"account", *socketGroupFlag, "uid", account.Uid)
			os.Exit(2)
		}
		registryCertificates, err := newRegistryCertificates(*containerEngineFlag)
		if err != nil {
			logger.Error("could not start the container admission control", "error", err.Error())
			os.Exit(2)
		}
		handler = &forwardingHandler{
			dockerSocket:         *dockerFlag,
			allowed:              allowed,
			client:               unixSocketClient(*dockerFlag, *answerTimeoutFlag),
			logger:               logger,
			registryCertificates: registryCertificates,
			seccompFilterFiles:   newSeccompFilterFiles(*containerEngineFlag, *listenFlag),
			admission: &admissionPolicy{
				serviceAccountUID:   serviceAccountUID,
				refusedMountSources: defaultRefusedMountSources,
				resolve:             filepath.EvalSymlinks,
				ownerOf:             fileOwner,
				readerGroupID:       readergroup.ID,
			},
		}
	}
	if err := run(*listenFlag, *socketGroupFlag, *policyFlag, handler, logger); err != nil {
		logger.Error("the container admission control stopped", "error", err.Error())
		os.Exit(1)
	}
}

// unixSocketClient is an HTTP client that reaches the machine's Docker
// socket, whatever address a request names.
//
// It bounds only how long Docker takes to start answering
// (ResponseHeaderTimeout), never the whole request: an image pull streams its
// progress for as long as the image takes, and a followed log streams for as
// long as the model runs, hours of silence included. The caller ends a request
// it no longer wants by closing its connection, which cancels the forwarded
// request with it (http.Request.Context); a total deadline here would cut
// every long answer at the same minute instead.
func unixSocketClient(dockerSocket string, answerTimeout time.Duration) *http.Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, "unix", dockerSocket)
		},
		MaxIdleConns:          8,
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    true,
		MaxConnsPerHost:       0,
		ResponseHeaderTimeout: answerTimeout,
	}
	return &http.Client{Transport: transport}
}

// run serves the proxy until a signal stops it. The node's proxy listens on
// its own unix socket, created by this process (removed first if a previous
// proxy left it behind), so its permissions are this proxy's own decision.
// The control plane's proxy runs in a container of the control plane's
// compose stack and listens on TCP inside that stack's network, where only
// the update-sidecar is meant to reach it; it never publishes a port.
func run(listenAddress, socketGroup, policy string, handler http.Handler, logger *slog.Logger) error {
	var listener net.Listener
	var err error
	if policy == policyControlPlane && !strings.HasPrefix(listenAddress, "/") {
		listener, err = net.Listen("tcp", listenAddress)
		if err != nil {
			return fmt.Errorf("could not listen on %s: %w", listenAddress, err)
		}
	} else {
		listener, err = listenReplacingStaleSocket(listenAddress, socketGroup)
		if err != nil {
			return err
		}
	}
	defer func() { _ = listener.Close() }()

	proxy := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	serverError := make(chan error, 1)
	go func() { serverError <- proxy.Serve(listener) }()
	logger.Info("the container admission control is serving", "listen", listenAddress, "policy", policy)

	select {
	case <-ctx.Done():
		shutdownContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = proxy.Shutdown(shutdownContext)
		return nil
	case err := <-serverError:
		return err
	}
}

// forwardingHandler answers one request: an allowlisted operation is
// forwarded whole (method, path, query, body, and the streamed response),
// and anything else is refused with 403 and the reason, so a caller can
// never discover what else exists.
type forwardingHandler struct {
	dockerSocket string
	allowed      []route
	client       *http.Client
	logger       *slog.Logger
	// admission checks the body of every container and network creation
	// (admission.go); nil only in tests of the forwarding itself.
	admission *admissionPolicy
	// registryCertificates writes the engine's certs.d file for the
	// registry of every image pull before it is forwarded
	// (registrycertificates.go); nil writes none.
	registryCertificates *registryCertificates
	// seccompFilterFiles gives the engine an admitted creation's seccomp
	// filter as a file instead of text (seccompfilterfiles.go); nil on an
	// engine that reads the text.
	seccompFilterFiles *seccompFilterFiles
}

// maximumCreateBody bounds a creation request's body: the node's largest is a
// few kilobytes (environment, labels, mounts).
const maximumCreateBody = 1 << 20

func (h *forwardingHandler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	if !routeList(h.allowed).matches(request.Method, request.URL.Path) {
		h.logger.Warn("refused a request outside the allowlist",
			"method", request.Method, "path", request.URL.Path)
		http.Error(response,
			"this proxy allows only the operations its allowlist names; this request is not one of them",
			http.StatusForbidden)
		return
	}
	// The forwarded path is the CANONICAL one — the same form the
	// allowlist matched — so a request spelled with dot segments under an
	// allowed prefix forwards as the operation it actually names, and
	// Docker's own router never resolves segments this proxy did not
	// match. The query is the caller's own and rides untouched.
	forwardedPath := canonicalPath(request.URL.Path)
	body := io.Reader(request.Body)
	if h.admission != nil && request.Method == http.MethodPost {
		checked, refusal := h.admit(stripVersionPrefix(forwardedPath), request)
		if refusal != nil {
			h.logger.Warn("refused a creation request outside the inference node's shape",
				"method", request.Method, "path", request.URL.Path, "refusal", refusal.Error())
			http.Error(response, refusal.Error(), http.StatusForbidden)
			return
		}
		if checked != nil && h.seccompFilterFiles != nil && stripVersionPrefix(forwardedPath) == "/containers/create" {
			withFile, err := h.seccompFilterFiles.asFilePath(checked)
			if err != nil {
				h.logger.Error("could not give the container engine a creation's seccomp filter as a file; the container is not created",
					"method", request.Method, "path", request.URL.Path, "error", err.Error())
				http.Error(response,
					"the container admission control could not give Podman the container's seccomp filter as a file, so the container is not created: "+err.Error(),
					http.StatusInternalServerError)
				return
			}
			checked = withFile
		}
		if checked != nil {
			body = bytes.NewReader(checked)
			request.ContentLength = int64(len(checked))
		}
	}
	if h.registryCertificates != nil && request.Method == http.MethodPost && stripVersionPrefix(forwardedPath) == "/images/create" {
		h.registryCertificates.prepare(request.URL.Query().Get("fromImage"), h.logger)
	}
	forwardedURL := forwardedPath
	if request.URL.RawQuery != "" {
		forwardedURL += "?" + request.URL.RawQuery
	}
	// The server-side request's URL arrived with no scheme and no host
	// (a unix-socket request); the HTTP client needs both, and the
	// unix-socket transport ignores the address they name. A request that
	// already carries a scheme (a test client, or a future TCP listener)
	// keeps its own scheme and host, with the canonical path.
	if request.URL.Scheme != "" && request.URL.Host != "" {
		forwardedURL = request.URL.Scheme + "://" + request.URL.Host + forwardedURL
	} else {
		forwardedURL = "http://docker.invalid" + forwardedURL
	}
	forwarded, err := http.NewRequestWithContext(request.Context(), request.Method, forwardedURL, body)
	if err != nil {
		http.Error(response, "could not build the forwarded request", http.StatusInternalServerError)
		return
	}
	forwarded.Header = request.Header
	answer, err := h.client.Do(forwarded)
	if err != nil {
		h.logger.Warn("the forwarded request failed",
			"method", request.Method, "path", request.URL.Path, "error", err.Error())
		http.Error(response, "the Docker socket did not answer the forwarded request", http.StatusBadGateway)
		return
	}
	defer func() { _ = answer.Body.Close() }()
	for name, values := range answer.Header {
		for _, value := range values {
			response.Header().Add(name, value)
		}
	}
	response.WriteHeader(answer.StatusCode)
	if err := copyFlushing(response, answer.Body); err != nil {
		// The caller has its status already; the log keeps why the rest of
		// the answer stopped (most often the caller closing its connection).
		h.logger.Warn("the forwarded answer stopped before its end",
			"method", request.Method, "path", request.URL.Path, "error", err.Error())
	}
}

// copyFlushing passes Docker's answer to the caller chunk by chunk, flushing
// after each one. A plain io.Copy would hold the answer in the response
// writer's buffer until 4 KiB collect: an image pull's progress or a followed
// log's lines would reach the inference node late, and a quiet model's log not
// at all. io.Copy is not used for that reason.
func copyFlushing(response http.ResponseWriter, body io.Reader) error {
	controller := http.NewResponseController(response)
	if err := controller.Flush(); err != nil {
		return fmt.Errorf("could not send the answer's status: %w", err)
	}
	buffer := make([]byte, 32*1024)
	for {
		read, readErr := body.Read(buffer)
		if read > 0 {
			if _, err := response.Write(buffer[:read]); err != nil {
				return fmt.Errorf("could not pass the answer on: %w", err)
			}
			if err := controller.Flush(); err != nil {
				return fmt.Errorf("could not pass the answer on: %w", err)
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return fmt.Errorf("the answer from Docker could not be read to its end: %w", readErr)
		}
	}
}

// admit reads and checks the body of a creation request. It answers the body
// to forward (the bytes it checked, never a second read of the caller's
// stream), or nil when the request is no creation and is forwarded as it came.
func (h *forwardingHandler) admit(path string, request *http.Request) ([]byte, error) {
	var check func([]byte) error
	switch path {
	case "/containers/create":
		check = h.admission.checkContainerCreate
	case "/networks/create":
		check = checkNetworkCreate
	default:
		if strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/update") {
			return nil, admissionRefusal{Field: "the container update", Reason: "the inference node never changes a container's configuration after creating it"}
		}
		return nil, nil
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, maximumCreateBody+1))
	if err != nil {
		return nil, admissionRefusal{Field: "the request body", Reason: "it could not be read: " + err.Error()}
	}
	if len(body) > maximumCreateBody {
		return nil, admissionRefusal{Field: "the request body", Reason: "it is larger than 1 MiB"}
	}
	if err := check(body); err != nil {
		return nil, err
	}
	return body, nil
}

// route is one allowed operation, written as the Docker Engine API
// specification names it: a method and a path whose {parameter} segments
// stand for any value ("DELETE /networks/{id}"). A path matches only when it
// has the same segments: a parameter never stands for a "/", so no allowed
// operation can reach another one below it ({id}/exec is never {id}).
//
// The {name} of an image is the one parameter that spans segments, because an
// image reference does ("registry.example.com/team/model:v1"), and Docker's
// own router reads it the same way.
type route struct {
	method string
	path   string
}

func (r route) matches(method, rawPath string) bool {
	if r.method != method {
		return false
	}
	// The path is canonicalized before any comparison: a caller once
	// reached a refused operation by spelling its path with dot segments
	// under an allowed prefix (/containers/../networks/create matched the
	// containers/ prefix as raw text, then Docker's own router resolved
	// the segments to the network creation it had refused). The match
	// decides on the path as it will be FORWARDED — the canonical form —
	// so what matches is what Docker executes, and nothing else.
	// The version negotiation prefix: the node asks for /vX.YZ/containers/json,
	// and the allowlist names the unversioned operation.
	requestPath := stripVersionPrefix(canonicalPath(rawPath))
	imageReferences := strings.HasPrefix(r.path, "/images/")
	return pathMatchesOperation(strings.Split(r.path, "/"), strings.Split(requestPath, "/"), imageReferences)
}

// pathMatchesOperation matches request segments against an operation's
// segments: a literal segment matches itself, and a {parameter} one non-empty
// segment, or, for an image operation's {name}, one or more, as long as the
// operation's remaining segments still match the rest of the request.
func pathMatchesOperation(operation, request []string, imageReferences bool) bool {
	if len(operation) == 0 {
		return len(request) == 0
	}
	if len(request) == 0 {
		return false
	}
	segment := operation[0]
	switch {
	case segment == "{name}" && imageReferences:
		for taken := 1; taken <= len(request)-(len(operation)-1); taken++ {
			if !nonEmptySegments(request[:taken]) {
				return false
			}
			if pathMatchesOperation(operation[1:], request[taken:], imageReferences) {
				return true
			}
		}
		return false
	case strings.HasPrefix(segment, "{") && strings.HasSuffix(segment, "}"):
		return request[0] != "" && pathMatchesOperation(operation[1:], request[1:], imageReferences)
	default:
		return segment == request[0] && pathMatchesOperation(operation[1:], request[1:], imageReferences)
	}
}

func nonEmptySegments(segments []string) bool {
	for _, segment := range segments {
		if segment == "" {
			return false
		}
	}
	return true
}

type routeList []route

func (list routeList) matches(method, path string) bool {
	for _, candidate := range list {
		if candidate.matches(method, path) {
			return true
		}
	}
	return false
}

// The two policies, by the names the -policy flag takes.
const (
	policyInferenceNode = "inference-node"
	policyControlPlane  = "control-plane"
)

// checkPolicy refuses a start without a policy, or with one this program does
// not have. There is no default: a start line that leaves the flag out would
// otherwise run one of the two without saying which.
func checkPolicy(policy string) error {
	switch policy {
	case policyInferenceNode, policyControlPlane:
		return nil
	case "":
		return fmt.Errorf("-policy is required and has no default: name %s (on an inference node) or %s (in the control plane's compose stack)",
			policyInferenceNode, policyControlPlane)
	default:
		return fmt.Errorf("the policy %q does not exist: the policies are %s (the inference node's Docker operations, every container it creates checked) and %s (update-jobs only)",
			policy, policyInferenceNode, policyControlPlane)
	}
}

// inferenceNodeAllowlist is the inference node's deployment surface, exactly
// the Docker Engine API operations the lifecycle manager calls: it creates,
// starts, stops, inspects, and removes replica containers and their networks,
// pulls and removes the images they run, and reads logs and the daemon's
// events for the transparency records. Every other operation is refused,
// above all those that administer the daemon (swarm, plugins, volumes,
// prune), run code (build, exec, attach), or copy data out (export, archive,
// image save).
//
// The lifecycle manager records the operations it calls
// (testdata/node-docker-operations.txt), and the tests check every operation
// of the Docker Engine API specification against this list: each recorded one
// must be allowed, and every other must be refused.
var inferenceNodeAllowlist = routeList{
	{http.MethodGet, "/_ping"},
	{http.MethodGet, "/version"},
	{http.MethodGet, "/info"},
	// What the engine's stores hold on disk; a read, computed by the engine.
	{http.MethodGet, "/system/df"},
	{http.MethodGet, "/events"},
	{http.MethodGet, "/containers/json"},
	{http.MethodPost, "/containers/create"},
	{http.MethodGet, "/containers/{id}/json"},
	{http.MethodGet, "/containers/{id}/logs"},
	{http.MethodGet, "/containers/{id}/top"},
	{http.MethodPost, "/containers/{id}/start"},
	{http.MethodPost, "/containers/{id}/stop"},
	{http.MethodPost, "/containers/{id}/wait"},
	{http.MethodDelete, "/containers/{id}"},
	{http.MethodPost, "/images/create"},
	{http.MethodGet, "/images/{name}/json"},
	{http.MethodDelete, "/images/{name}"},
	{http.MethodGet, "/networks"},
	{http.MethodPost, "/networks/create"},
	{http.MethodDelete, "/networks/{id}"},
}

// listenReplacingStaleSocket creates the proxy's own listen socket: a
// socket left by a crashed previous proxy would make Listen fail with an
// address-in-use that no retry resolves, and the file is this proxy's own,
// so replacing it is safe. The permissions are the ownership story: 0660
// under the service account that runs this proxy, so that account reaches
// Docker through this socket alone and the docker group is never needed
// and never joined.
func listenReplacingStaleSocket(listenPath, socketGroup string) (net.Listener, error) {
	_ = os.Remove(listenPath)
	if err := os.MkdirAll(filepath.Dir(listenPath), 0o755); err != nil {
		return nil, fmt.Errorf("could not create the proxy socket's directory at %s: %w", filepath.Dir(listenPath), err)
	}
	listener, err := net.Listen("unix", listenPath)
	if err != nil {
		return nil, fmt.Errorf("could not listen on the proxy socket at %s: %w", listenPath, err)
	}
	// The listen socket is the handover: this proxy is the one deliberately
	// privileged component (it must reach the machine's Docker socket to
	// forward), and it hands its own socket to the named group so the
	// service account reaches an allowlist of Docker operations through
	// this socket alone. The docker group is never needed by the account
	// and never joined.
	if err := handSocketToListeners(listenPath, socketGroup); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return listener, nil
}

// handSocketToListeners sets the socket's group and permissions. When the
// group lookup fails (a name that does not exist on this machine), the
// permissions stay root-only and the refusal names the group, so an
// operator reads what to fix rather than debugging a silent denial.
func handSocketToListeners(listenPath, socketGroup string) error {
	group, err := user.LookupGroup(socketGroup)
	if err != nil {
		return fmt.Errorf(
			"could not hand the proxy socket at %s to the group %q: %w; "+
				"the socket stays reachable by this proxy's own user only, "+
				"so the service account cannot reach Docker through it until "+
				"the group exists or the flag names one that does",
			listenPath, socketGroup, err)
	}
	groupID, err := strconv.Atoi(group.Gid)
	if err != nil {
		return fmt.Errorf("could not read the group %q's id: %w", socketGroup, err)
	}
	if err := os.Chown(listenPath, -1, groupID); err != nil {
		return fmt.Errorf("could not set the proxy socket's group at %s: %w", listenPath, err)
	}
	if err := os.Chmod(listenPath, 0o660); err != nil {
		return fmt.Errorf("could not set the proxy socket's permissions at %s: %w", listenPath, err)
	}
	return nil
}

// stripVersionPrefix removes the Docker Engine API version negotiation
// prefix (/vX.YZ/) from a path so the allowlist matches the operation,
// whatever API version the client negotiated. Paths without a prefix
// (the proxy's own health checks, a client that did not negotiate) pass
// through unchanged.
// canonicalPath resolves a request path to the form the allowlist
// matches and the proxy forwards: dot segments and duplicate slashes
// collapsed (net/path.Clean semantics), with the trailing slash
// preserved — the allowlisted prefixes end in one, and
// path.Clean("/containers/") is "/containers" without it. The decoded
// path is the input (net/http already percent-decoded it), so an
// encoded dot segment (%2e%2e) is resolved the same as a literal one.
func canonicalPath(rawPath string) string {
	cleaned := path.Clean(rawPath)
	if strings.HasSuffix(rawPath, "/") && cleaned != "/" {
		cleaned += "/"
	}
	return cleaned
}

func stripVersionPrefix(path string) string {
	if !strings.HasPrefix(path, "/v") {
		return path
	}
	rest := path[2:]
	slash := strings.Index(rest, "/")
	if slash < 0 {
		return path
	}
	prefix := rest[:slash]
	// Only a dotted-numeric version prefix is stripped: /v1.44/, never
	// /var/ or a path that happens to start with v.
	for _, char := range prefix {
		if (char < '0' || char > '9') && char != '.' {
			return path
		}
	}
	return "/" + rest[slash+1:]
}

// socketOnHost is where the update-job finds the container engine's socket on
// the host: the path given for the host, or this program's own socket path when
// it runs on the host itself.
func socketOnHost(hostPath, ownPath string) string {
	if hostPath != "" {
		return hostPath
	}
	return ownPath
}

// proxyFromEnvironment is the operator's forward proxy as this service's
// environment carries it: HTTPS_PROXY (or https_proxy, or, when neither is
// set, ALL_PROXY or all_proxy) and NO_PROXY (or no_proxy), the spellings the
// platform accepts, so the update-job gets the value the operator wrote
// whichever spelling they used. Two spellings of one variable with different
// values are refused, naming both.
func proxyFromEnvironment(getenv func(string) string) (httpsProxy, noProxy string, err error) {
	httpsProxy, err = spellingsOf(getenv, "HTTPS_PROXY")
	if err != nil {
		return "", "", err
	}
	if httpsProxy == "" {
		if httpsProxy, err = spellingsOf(getenv, "ALL_PROXY"); err != nil {
			return "", "", err
		}
	}
	noProxy, err = spellingsOf(getenv, "NO_PROXY")
	if err != nil {
		return "", "", err
	}
	return httpsProxy, noProxy, nil
}

// spellingsOf is the value of one variable across its upper- and lower-case
// spellings; both set with different values is an error naming both.
func spellingsOf(getenv func(string) string, variable string) (string, error) {
	lower := strings.ToLower(variable)
	upperValue, lowerValue := strings.TrimSpace(getenv(variable)), strings.TrimSpace(getenv(lower))
	if upperValue != "" && lowerValue != "" && upperValue != lowerValue {
		return "", fmt.Errorf("%s and %s are both set in this service's environment, with different values.\n"+
			"Cause: the two spellings name different values and the service cannot tell which one you mean.\n"+
			"Fix:\n"+
			"  1. Keep one of them in the machine's config file and delete the other, or give both the same value.\n"+
			"  2. Apply the settings again", variable, lower)
	}
	if upperValue != "" {
		return upperValue, nil
	}
	return lowerValue, nil
}
