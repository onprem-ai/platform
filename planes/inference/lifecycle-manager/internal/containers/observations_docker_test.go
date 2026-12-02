package containers

import (
	"encoding/json"
	"strings"
	"testing"
)

// The image's size is the inspect's Size when it is a non-negative whole
// number, else 0.
func TestImageRecordSizeBytes(t *testing.T) {
	cases := []struct {
		value any
		want  uint64
	}{
		{float64(987654321), 987654321},
		{float64(0), 0},
		{float64(-5), 0},
		{float64(1.5), 0},
		{int(7), 7},
		{int64(-1), 0},
		{json.Number("42"), 42},
		{json.Number("not-a-number"), 0},
		{"big", 0},
		{true, 0},
		{nil, 0},
	}
	for _, testCase := range cases {
		if got := decodeImageRecord(map[string]any{"Size": testCase.value}).SizeBytes; got != testCase.want {
			t.Errorf("SizeBytes(Size: %v) = %d, want %d", testCase.value, got, testCase.want)
		}
	}
	if got := decodeImageRecord(map[string]any{}).SizeBytes; got != 0 {
		t.Errorf("SizeBytes(no Size) = %d, want 0", got)
	}
}

// The repository digests are the inspect's RepoDigests, text entries only.
func TestImageRecordRepoDigests(t *testing.T) {
	record := decodeImageRecord(map[string]any{"RepoDigests": []any{"a@sha256:1", 7, "b@sha256:2"}})
	if strings.Join(record.RepoDigests, ",") != "a@sha256:1,b@sha256:2" {
		t.Fatalf("RepoDigests = %v", record.RepoDigests)
	}
}

// A data root directory the daemon does not report as text is said as what
// the answer carried, never coerced into a path.
func TestDaemonFactsNameADataRootDirectoryThatIsNotText(t *testing.T) {
	cases := []struct {
		value any
		want  string
	}{
		{nil, "<nil>"},
		{123.0, "123"},
		{"", ""},
		{true, "true"},
	}
	for _, testCase := range cases {
		payload := map[string]any{}
		if testCase.value != nil {
			payload["DockerRootDir"] = testCase.value
		}
		facts := decodeDaemonFacts(payload)
		if facts.DataRootDirectory != "" || facts.DataRootDirectoryAnswer != testCase.want {
			t.Errorf("DockerRootDir %v: facts = %+v, want the answer %q", testCase.value, facts, testCase.want)
		}
	}
	facts := decodeDaemonFacts(map[string]any{
		"DockerRootDir":   "/var/lib/docker",
		"Runtimes":        map[string]any{"runc": map[string]any{}, "nvidia": map[string]any{}},
		"CDISpecDirs":     []any{"/etc/cdi"},
		"SecurityOptions": []any{"name=seccomp", "name=selinux"},
		"OperatingSystem": "Rocky Linux 10",
	})
	if facts.DataRootDirectory != "/var/lib/docker" || facts.DataRootDirectoryAnswer != "" ||
		strings.Join(facts.RegisteredRuntimes, ",") != "nvidia,runc" || !facts.RegistersRuntime("nvidia") ||
		strings.Join(facts.CDISpecDirectories, ",") != "/etc/cdi" ||
		strings.Join(facts.SecurityOptions, ",") != "name=seccomp,name=selinux" ||
		facts.OperatingSystem != "Rocky Linux 10" {
		t.Fatalf("facts = %+v", facts)
	}
}

// One container inspect document becomes the typed inspection, and its
// document is rendered whole with only the environment entries redacted.
func TestContainerInspectionKeepsTheDocumentAndRedactsOnlyTheEnvironment(t *testing.T) {
	inspection, err := DecodeDockerContainerInspection([]byte(`{
		"Id": "c1", "Name": "/engine", "RestartCount": 2,
		"Config": {"Image": "vllm:1", "Labels": {"a": "b"}, "Env": ["SECRET=x", "PLAIN"]},
		"State": {"Status": "exited", "Running": false, "ExitCode": 3, "Error": "oom", "StartedAt": "2026-01-01T00:00:00Z"},
		"Mounts": [{"Type": "bind", "Source": "/srv", "Destination": "/m", "RW": false}],
		"Unanticipated": {"kept": true}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if inspection.ContainerID != "c1" || inspection.ContainerName != "engine" || inspection.ImageReference != "vllm:1" ||
		inspection.StateWord != "exited" || inspection.Running || *inspection.ExitCode != 3 || *inspection.RestartCount != 2 ||
		inspection.StateError != "oom" || inspection.StartedAt != "2026-01-01T00:00:00Z" || inspection.Labels["a"] != "b" ||
		len(inspection.Mounts) != 1 || !inspection.Mounts[0].ReadOnly || inspection.Mounts[0].Source != "/srv" {
		t.Fatalf("inspection = %+v", inspection)
	}
	document, err := inspection.DocumentJSON(func(entry string, isText bool) (string, bool) {
		name, _, hasValue := strings.Cut(entry, "=")
		return name + "=<redacted>", isText && hasValue
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(document), `"SECRET=\u003credacted\u003e"`) || strings.Contains(string(document), "SECRET=x") ||
		!strings.Contains(string(document), `"PLAIN"`) || !strings.Contains(string(document), `"Unanticipated":{"kept":true}`) {
		t.Fatalf("document = %s", document)
	}
	again, _ := inspection.DocumentJSON(func(string, bool) (string, bool) { return "", false })
	if !strings.Contains(string(again), "SECRET=x") {
		t.Fatalf("the redaction changed the inspection itself: %s", again)
	}
}

// The security options are the daemon's text entries: an entry of another
// shape is left out, and a list under another shape reads as none.
func TestDaemonFactsReadTheSecurityOptionsShapes(t *testing.T) {
	cases := []struct {
		name    string
		options any
		want    string
	}{
		{"nothing reported", nil, ""},
		{"a shape other than strings does not crash the read", []any{42, "name=selinux"}, "name=selinux"},
		{"options under the wrong shape", "name=selinux", ""},
	}
	for _, test := range cases {
		payload := map[string]any{}
		if test.options != nil {
			payload["SecurityOptions"] = test.options
		}
		if got := strings.Join(decodeDaemonFacts(payload).SecurityOptions, ","); got != test.want {
			t.Errorf("%s: SecurityOptions = %q, want %q", test.name, got, test.want)
		}
	}
}
