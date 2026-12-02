package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The Docker Engine API operations, checked against the inference node's
// allowlist the way the Compose keys are checked against its plan format:
// every operation the API has, not a hand-picked list of examples. Two files
// of test data name them:
//
//   - docker-engine-api/v1.44-operations.txt: every operation of the Docker
//     Engine API v1.44, the version every request of the node asks for, read
//     from the API's own specification beside it.
//   - node-docker-operations.txt: the operations the lifecycle manager calls,
//     written by its own test, which calls every method of its Docker client.
//
// Each operation the node calls must be allowed, and each one it never calls
// must be refused. A call the node starts making fails the node's test first,
// with the instruction to review the allowlist and regenerate the file.

func readOperationList(t *testing.T, name string) []string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var operations []string
	for _, line := range strings.Split(strings.TrimSpace(string(content)), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			operations = append(operations, line)
		}
	}
	return operations
}

// sampleRequestPaths answers request paths that name one operation: each
// {parameter} filled with a value, and an image's {name} also filled with a
// reference that has a registry, a port, and a namespace.
func sampleRequestPaths(path string) []string {
	parameter := regexp.MustCompile(`\{[^/]+\}`)
	samples := []string{parameter.ReplaceAllString(path, "abc123")}
	if strings.Contains(path, "{name}") {
		samples = append(samples, strings.ReplaceAll(path, "{name}", "registry.example.com:5000/team/model:v1"))
	}
	for _, sample := range slices.Clone(samples) {
		samples = append(samples, "/v1.44"+sample)
	}
	return samples
}

func TestEveryDockerOperationIsAllowedExactlyWhenTheNodeCallsIt(t *testing.T) {
	specified := readOperationList(t, filepath.Join("docker-engine-api", "v1.44-operations.txt"))
	called := readOperationList(t, "node-docker-operations.txt")
	if len(specified) < 100 {
		t.Fatalf("the Docker Engine API v1.44 has more than 100 operations; the list names %d", len(specified))
	}
	for _, operation := range called {
		if !slices.Contains(specified, operation) {
			t.Errorf("the node calls %s, which is no operation of the Docker Engine API v1.44", operation)
		}
	}
	for _, operation := range specified {
		method, path, _ := strings.Cut(operation, " ")
		want := slices.Contains(called, operation)
		for _, sample := range sampleRequestPaths(path) {
			if got := inferenceNodeAllowlist.matches(method, sample); got != want {
				if want {
					t.Errorf("the node calls %s, but the proxy refuses %s %s: add it to inferenceNodeAllowlist",
						operation, method, sample)
				} else {
					t.Errorf("the node never calls %s, but the proxy allows %s %s: remove what allows it from inferenceNodeAllowlist",
						operation, method, sample)
				}
			}
		}
	}
}

// The allowlist names operations in the specification's own words, each one
// the node calls: an entry the node no longer needs, or one spelled other than
// the specification spells it, fails here.
func TestTheAllowlistNamesOnlyOperationsTheNodeCalls(t *testing.T) {
	called := readOperationList(t, "node-docker-operations.txt")
	var allowed []string
	for _, entry := range inferenceNodeAllowlist {
		allowed = append(allowed, entry.method+" "+entry.path)
	}
	slices.Sort(allowed)
	if !slices.Equal(allowed, called) {
		t.Fatalf("inferenceNodeAllowlist names:\n%s\nbut the node calls:\n%s",
			strings.Join(allowed, "\n"), strings.Join(called, "\n"))
	}
}
