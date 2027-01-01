package iouringseccomp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The embedded default is Docker's own, unchanged: it is what every admitted
// filter is compared with below. Replacing it with a newer release of
// github.com/moby/profiles means replacing this digest with that file's.
const dockerDefaultSHA256 = "6416b47770785a41ac59073cdc77d9fe98517df2799dc83ef207e622de3053f6"

// The admitted filters, by file name. A deploy profile ships one of these
// files byte for byte, and the control plane and the profile format's
// specification name the same digests: a file added or changed here is added
// or changed there.
var admittedFilterSHA256s = map[string]string{
	"docker-0.3.0-io-uring.json": "c597f3d5cf32d0bca8dd5d728ceb1e279d3953be533e87db200554ad35b2b276",
}

type rule struct {
	Names  []string `json:"names"`
	Action string   `json:"action"`
}

func decodedProfile(t *testing.T, text string) map[string]json.RawMessage {
	t.Helper()
	var profile map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &profile); err != nil {
		t.Fatalf("the profile is not a JSON object: %v", err)
	}
	return profile
}

func rulesOf(t *testing.T, profile map[string]json.RawMessage) []json.RawMessage {
	t.Helper()
	var rules []json.RawMessage
	if err := json.Unmarshal(profile["syscalls"], &rules); err != nil {
		t.Fatalf("the profile's rules are not a list: %v", err)
	}
	return rules
}

func compact(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func admittedFilterFiles(t *testing.T) map[string][]byte {
	t.Helper()
	entries, err := fs.ReadDir(filterFiles, "filters")
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, entry := range entries {
		content, err := fs.ReadFile(filterFiles, "filters/"+entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = content
	}
	return files
}

func TestTheEmbeddedDefaultFilterIsDockersOwnFile(t *testing.T) {
	digest := sha256.Sum256(dockerDefault)
	if got := hex.EncodeToString(digest[:]); got != dockerDefaultSHA256 {
		t.Fatalf("docker-default.json has digest %s, not %s: it is no longer the file of github.com/moby/profiles this package names", got, dockerDefaultSHA256)
	}
}

func TestDockersDefaultFilterAllowsNoIOUringCall(t *testing.T) {
	for _, raw := range rulesOf(t, decodedProfile(t, string(dockerDefault))) {
		var parsed rule
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatal(err)
		}
		for _, name := range parsed.Names {
			if strings.HasPrefix(name, "io_uring") {
				t.Fatalf("Docker's default filter names %s: a filter that adds the io_uring calls would then add nothing, and this package's reason is gone", name)
			}
		}
	}
}

func TestTheAdmittedFiltersAreExactlyTheReviewedFiles(t *testing.T) {
	files := admittedFilterFiles(t)
	if len(files) != len(admittedFilterSHA256s) {
		t.Fatalf("filters/ holds %d files, the reviewed list %d", len(files), len(admittedFilterSHA256s))
	}
	for name, content := range files {
		digest := sha256.Sum256(content)
		if got := hex.EncodeToString(digest[:]); got != admittedFilterSHA256s[name] {
			t.Errorf("filters/%s has digest %s, the reviewed list says %q", name, got, admittedFilterSHA256s[name])
		}
	}
}

// What an admitted filter opens is exactly the three calls: every other rule
// and every top-level setting is Docker's default, in Docker's order.
func TestEveryAdmittedFilterIsDockersDefaultWithTheIOUringCallsAllowed(t *testing.T) {
	standard := decodedProfile(t, string(dockerDefault))
	standardRules := rulesOf(t, standard)
	for name, content := range admittedFilterFiles(t) {
		filter := decodedProfile(t, string(content))
		for field, value := range standard {
			if field == "syscalls" {
				continue
			}
			if compact(t, filter[field]) != compact(t, value) {
				t.Errorf("%s: %s differs from Docker's default", name, field)
			}
		}
		if len(filter) != len(standard) {
			t.Errorf("%s has %d top-level fields, Docker's default %d", name, len(filter), len(standard))
		}
		rules := rulesOf(t, filter)
		if len(rules) != len(standardRules)+1 {
			t.Fatalf("%s has %d rules, Docker's default %d: it must add one rule", name, len(rules), len(standardRules))
		}
		for index, standardRule := range standardRules {
			if compact(t, rules[index]) != compact(t, standardRule) {
				t.Fatalf("%s: rule %d differs from Docker's default", name, index)
			}
		}
		var added map[string]any
		if err := json.Unmarshal(rules[len(rules)-1], &added); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"names": []any{"io_uring_enter", "io_uring_register", "io_uring_setup"}, "action": "SCMP_ACT_ALLOW"}
		if !reflect.DeepEqual(added, want) {
			t.Errorf("%s adds the rule %v, not %v", name, added, want)
		}
		if names := added["names"].([]any); len(names) != len(SystemCalls) || !slices.ContainsFunc(SystemCalls, func(call string) bool { return call == names[0] }) {
			t.Errorf("%s: the added rule and SystemCalls disagree", name)
		}
	}
}

func TestOnlyAnAdmittedFilterByteForByteIsAdmitted(t *testing.T) {
	for name, content := range admittedFilterFiles(t) {
		if !IsAdmittedFilter(content) {
			t.Errorf("%s is not admitted", name)
		}
		if !AdmitsSecurityOption(SecurityOption(content)) {
			t.Errorf("the security option of %s is not admitted", name)
		}
		widened := strings.Replace(string(content), `"io_uring_setup"`, `"io_uring_setup",`+"\n\t\t\t\t"+`"bpf"`, 1)
		if widened == string(content) {
			t.Fatalf("%s does not name io_uring_setup", name)
		}
		for what, changed := range map[string]string{
			"one more call":            widened,
			"a trailing space":         string(content) + " ",
			"no trailing newline":      strings.TrimSuffix(string(content), "\n"),
			"Windows line endings":     strings.ReplaceAll(string(content), "\n", "\r\n"),
			"Docker's default, as is":  string(dockerDefault),
			"an empty file":            "",
			"a filter that allows all": `{"defaultAction":"SCMP_ACT_ALLOW"}`,
		} {
			if IsAdmittedFilter([]byte(changed)) {
				t.Errorf("%s with %s is admitted", name, what)
			}
			if AdmitsSecurityOption(SecurityOption([]byte(changed))) {
				t.Errorf("the security option of %s with %s is admitted", name, what)
			}
		}
		for _, option := range []string{"seccomp=unconfined", "apparmor=unconfined", "label=disable", "no-new-privileges:false", string(content), "seccomp:" + string(content), ""} {
			if AdmitsSecurityOption(option) {
				t.Errorf("the security option %.40q is admitted", option)
			}
		}
	}
}

// TestASecurityOptionNamesItsFilterFile: the container admission control
// writes a filter for Podman under the name its file has here, so a security
// option answers that name and the file's content, and the path form names a
// file.
func TestASecurityOptionNamesItsFilterFile(t *testing.T) {
	filter, err := filterFiles.ReadFile("filters/docker-0.3.0-io-uring.json")
	if err != nil {
		t.Fatal(err)
	}
	fileName, content, admitted := FilterOfSecurityOption(SecurityOption(filter))
	if !admitted || fileName != "docker-0.3.0-io-uring.json" || string(content) != string(filter) {
		t.Fatalf("the option of docker-0.3.0-io-uring.json answered the file %q, admitted %v", fileName, admitted)
	}
	for _, option := range []string{"seccomp=unconfined", "seccomp=/etc/passwd", "label=disable", string(filter)} {
		if _, _, admitted := FilterOfSecurityOption(option); admitted {
			t.Errorf("%.30q is no admitted filter, but was answered as one", option)
		}
	}
	if got := SecurityOptionOfFile("/run/filters/a.json"); got != "seccomp=/run/filters/a.json" {
		t.Fatalf("the security option of a file is %q", got)
	}
}
