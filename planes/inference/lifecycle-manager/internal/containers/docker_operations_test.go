package containers

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.yaml.in/yaml/v4"
)

// The Docker Engine API operations this node calls, written to the
// container-admission-control's test data. The proxy forwards only the operations
// its allowlist names, and its tests check every operation of the Docker
// Engine API against that list: each one this node calls must be allowed, and
// each one it never calls must be refused. A call this node starts making
// changes the file and fails here first, before a customer's proxy refuses it.
//
//	UPDATE_PROXY_SHAPES=1 go test ./internal/containers -run TestTheDockerOperationsAreTheNodesOwn

const (
	proxyOperationsFile = "../../../container-admission-control/testdata/node-docker-operations.txt"
	// The Docker Engine API's own specification of the version every request
	// asks for (negotiatedAPIPrefix), and the list of its operations the proxy's
	// tests read.
	dockerSpecificationFile  = "../../../container-admission-control/testdata/docker-engine-api/v1.44.yaml"
	dockerOperationsListFile = "../../../container-admission-control/testdata/docker-engine-api/v1.44-operations.txt"
)

// operationRecorder is a fake Docker daemon that answers every request with a
// success the client accepts, and records each request as the specification's
// operation it is ("DELETE /networks/{id}").
type operationRecorder struct {
	operations []specifiedOperation
	mutex      sync.Mutex
	recorded   map[string]bool
	unmatched  []string
}

func (r *operationRecorder) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	path := strings.TrimPrefix(request.URL.Path, negotiatedAPIPrefix)
	operation := ""
	for _, candidate := range r.operations {
		if candidate.method == request.Method && candidate.pattern.MatchString(path) {
			operation = candidate.name
			break
		}
	}
	r.mutex.Lock()
	if operation == "" {
		r.unmatched = append(r.unmatched, request.Method+" "+request.URL.Path)
	} else {
		r.recorded[operation] = true
	}
	r.mutex.Unlock()
	switch {
	case strings.HasSuffix(path, "/logs"), path == "/events", path == "/images/create", path == "/_ping":
		w.WriteHeader(http.StatusOK)
	case path == "/containers/json", path == "/networks":
		writeJSON(w, http.StatusOK, []any{})
	case strings.HasSuffix(path, "/top"):
		writeJSON(w, http.StatusOK, map[string]any{"Titles": []string{}, "Processes": [][]string{}})
	case request.Method == http.MethodDelete, strings.HasSuffix(path, "/start"), strings.HasSuffix(path, "/stop"):
		w.WriteHeader(http.StatusNoContent)
	default:
		writeJSON(w, http.StatusOK, map[string]any{"Id": "probe___", "StatusCode": 0})
	}
}

// specifiedOperation is one operation of the Docker Engine API specification:
// its name as the specification spells it, and a pattern matching the paths it
// names (each {parameter} matches one or more path segments, as an image
// reference with a registry and a namespace does).
type specifiedOperation struct {
	name    string
	method  string
	pattern *regexp.Regexp
}

var specificationParameter = regexp.MustCompile(`\\\{[^/]+\\\}`)

// dockerSpecificationOperations reads every operation of the stored Docker
// Engine API specification. A path with fixed segments is listed before a path
// with parameters, so /containers/json matches its own operation and never
// GET /containers/{id}.
func dockerSpecificationOperations(t *testing.T) []specifiedOperation {
	t.Helper()
	content, err := os.ReadFile(filepath.Clean(dockerSpecificationFile))
	if err != nil {
		t.Fatalf("read the Docker Engine API specification: %v", err)
	}
	var specification struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(content, &specification); err != nil {
		t.Fatalf("parse the Docker Engine API specification: %v", err)
	}
	var operations []specifiedOperation
	for path, methods := range specification.Paths {
		for method := range methods {
			upper := strings.ToUpper(method)
			if !slices.Contains([]string{"GET", "HEAD", "POST", "PUT", "DELETE"}, upper) {
				continue
			}
			pattern := "^" + specificationParameter.ReplaceAllString(regexp.QuoteMeta(path), `.+`) + "$"
			operations = append(operations, specifiedOperation{
				name: upper + " " + path, method: upper, pattern: regexp.MustCompile(pattern),
			})
		}
	}
	slices.SortFunc(operations, func(a, b specifiedOperation) int {
		aParameters, bParameters := strings.Count(a.name, "{"), strings.Count(b.name, "{")
		if aParameters != bParameters {
			return aParameters - bParameters
		}
		return strings.Compare(a.name, b.name)
	})
	return operations
}

// The proxy's tests read the plain list of operations beside the
// specification; the list is the specification's own, never edited by hand.
func TestTheDockerOperationListIsTheSpecification(t *testing.T) {
	var names []string
	for _, operation := range dockerSpecificationOperations(t) {
		names = append(names, operation.name)
	}
	slices.SortFunc(names, func(a, b string) int {
		aMethod, aPath, _ := strings.Cut(a, " ")
		bMethod, bPath, _ := strings.Cut(b, " ")
		if aPath != bPath {
			return strings.Compare(aPath, bPath)
		}
		return strings.Compare(aMethod, bMethod)
	})
	content, err := os.ReadFile(filepath.Clean(dockerOperationsListFile))
	if err != nil {
		t.Fatal(err)
	}
	var listed []string
	for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
		if !strings.HasPrefix(line, "#") {
			listed = append(listed, line)
		}
	}
	if !slices.Equal(listed, names) {
		t.Fatalf("%s does not list exactly the operations of %s; its operations are:\n%s",
			dockerOperationsListFile, dockerSpecificationFile, strings.Join(names, "\n"))
	}
}

// recordNodeDockerOperations calls every method of the node's Docker client
// against the recorder, and answers the operations they sent, sorted.
func recordNodeDockerOperations(t *testing.T) []string {
	t.Helper()
	recorder := &operationRecorder{operations: dockerSpecificationOperations(t), recorded: map[string]bool{}}
	client := newEngineTestServer(t, recorder.ServeHTTP)
	ctx := context.Background()
	image := "registry.example.com/team/model:v1@sha256:" + strings.Repeat("0", 64)
	calls := map[string]func() error{
		"Ping":          func() error { return client.Ping(ctx) },
		"DaemonVersion": func() error { _, err := client.DaemonVersion(ctx); return err },
		"DaemonFacts":   func() error { _, err := client.DaemonFacts(ctx); return err },
		"DiskUsage":     func() error { _, err := client.DiskUsage(ctx); return err },
		"PullImage": func() error {
			_, err := client.PullImage(ctx, image)
			return err
		},
		"PullImageEventsStream": func() error {
			return client.PullImageEventsStream(ctx, image, func(ImagePullEvent) error { return nil })
		},
		"InspectImage": func() error { _, err := client.InspectImage(ctx, image); return err },
		"RemoveImage":  func() error { return client.RemoveImage(ctx, image) },
		"CreateNetwork": func() error {
			_, err := client.CreateNetwork(ctx, NetworkCreateRequest{body: map[string]any{"Name": "probe___"}})
			return err
		},
		"RemoveNetwork": func() error { return client.RemoveNetwork(ctx, "probe___") },
		"ListNetworks":  func() error { _, err := client.ListNetworks(ctx, "probe___=1"); return err },
		"CreateContainer": func() error {
			_, err := client.CreateContainer(ctx, ContainerCreateRequest{containerName: "probe___", body: map[string]any{"Image": image}})
			return err
		},
		"StartContainer":    func() error { return client.StartContainer(ctx, "probe___") },
		"StopContainer":     func() error { return client.StopContainer(ctx, "probe___", 10) },
		"WaitContainer":     func() error { return client.WaitContainer(ctx, "probe___") },
		"RemoveContainer":   func() error { return client.RemoveContainer(ctx, "probe___", true) },
		"InspectContainer":  func() error { _, err := client.InspectContainer(ctx, "probe___"); return err },
		"TopContainer":      func() error { _, err := client.TopContainer(ctx, "probe___"); return err },
		"ContainerLogs":     func() error { _, err := client.ContainerLogs(ctx, "probe___", 1); return err },
		"ContainerLogLines": func() error { _, err := client.ContainerLogLines(ctx, "probe___", 1); return err },
		"ContainerLogsTail": func() error { _, err := client.ContainerLogsTail(ctx, "probe___", 10); return err },
		"ContainerLogLinesTail": func() error {
			_, err := client.ContainerLogLinesTail(ctx, "probe___", 10)
			return err
		},
		"ListContainers": func() error { _, err := client.ListContainers(ctx, "probe___=1"); return err },
		"DaemonEvents":   func() error { _, err := client.DaemonEvents(ctx, 1, 2); return err },
		"FollowContainerLogs": func() error {
			return client.FollowContainerLogs(ctx, "probe___", 10, func(LogLine) {})
		},
		"ReadContainerLogs": func() error {
			return client.ReadContainerLogs(ctx, "probe___", ContainerLogWindow{Tail: 10}, func(TimedLogLine) {})
		},
	}
	// Every exported method of the client that can reach Docker is called
	// above: a method added later fails here until it is, so the list of the
	// node's operations can never miss a call.
	notDockerCalls := []string{"Close", "SocketPath"}
	clientType := reflect.TypeOf(client)
	for index := range clientType.NumMethod() {
		name := clientType.Method(index).Name
		if _, called := calls[name]; !called && !slices.Contains(notDockerCalls, name) {
			t.Errorf("EngineClient.%s is not called by recordNodeDockerOperations: add it, so the proxy's "+
				"tests see the Docker operation it sends", name)
		}
	}
	for name, call := range calls {
		if err := call(); err != nil {
			t.Errorf("EngineClient.%s failed against the recording daemon: %v", name, err)
		}
	}
	if len(recorder.unmatched) > 0 {
		t.Errorf("these requests are no operation of the Docker Engine API %s specification: %v",
			strings.TrimPrefix(negotiatedAPIPrefix, "/v"), recorder.unmatched)
	}
	var operations []string
	for operation := range recorder.recorded {
		operations = append(operations, operation)
	}
	slices.Sort(operations)
	return operations
}

func TestTheDockerOperationsAreTheNodesOwn(t *testing.T) {
	if !strings.HasSuffix(dockerSpecificationFile, "/v"+strings.TrimPrefix(negotiatedAPIPrefix, "/v")+".yaml") {
		t.Fatalf("every request asks for the Docker Engine API %s, but the stored specification is %s: "+
			"store the specification of the version the node asks for", negotiatedAPIPrefix, dockerSpecificationFile)
	}
	operations := recordNodeDockerOperations(t)
	var encoded bytes.Buffer
	encoded.WriteString("# The Docker Engine API operations the inference node calls, one per line,\n" +
		"# as the specification names them. Written by the lifecycle manager's\n" +
		"# TestTheDockerOperationsAreTheNodesOwn; never edited by hand.\n")
	for _, operation := range operations {
		encoded.WriteString(operation + "\n")
	}
	path := filepath.Clean(proxyOperationsFile)
	if os.Getenv("UPDATE_PROXY_SHAPES") == "1" {
		if err := os.WriteFile(path, encoded.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	current, err := os.ReadFile(path) //nolint:gosec // the proxy's checked-in test data
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(current, encoded.Bytes()) {
		t.Fatalf("the Docker operations this node calls changed, so the container-admission-control may refuse them. "+
			"Review the allowlist in planes/inference/container-admission-control/main.go, then regenerate the proxy's test data:\n"+
			"  UPDATE_PROXY_SHAPES=1 go test ./internal/containers -run TestTheDockerOperationsAreTheNodesOwn\n"+
			"The node calls:\n%s", strings.Join(operations, "\n"))
	}
}
