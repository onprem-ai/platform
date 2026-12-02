package rootprograms

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
)

// writeConfiguration puts one configuration file in place at the path the layout
// names, as the installer writes it: root's, 0644, one KEY=value line per setting.
func (r *testRoot) writeConfiguration(body string) {
	r.t.Helper()
	path := r.path(r.layout.EnvFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func TestSelfCheckReadsTheDownloadServiceTheMachinesRootNamed(t *testing.T) {
	trial := newTestRoot(t)
	trial.writeConfiguration("# the configuration the installer wrote\nDISTRIBUTION_BASE_URL=https://mirror.example.internal/releases\n")

	got, err := SelfCheck(trial.deps)
	if err != nil {
		t.Fatalf("SelfCheck() error = %v", err)
	}
	if got != "https://mirror.example.internal/releases" {
		t.Fatalf("download service = %q, want the address the configuration names", got)
	}
}

func TestSelfCheckFallsBackToThePublishedServiceOnlyWhenTheSettingIsAbsent(t *testing.T) {
	trial := newTestRoot(t)
	// The setting is the operator's to leave out, and leaving it out means the
	// default; that is a different fact from having no configuration at all, which
	// the next test covers.
	trial.writeConfiguration("BOOTSTRAP_CONTROL_PLANE_ADDRESSES=192.0.2.7:9443\n")

	got, err := SelfCheck(trial.deps)
	if err != nil {
		t.Fatalf("SelfCheck() error = %v", err)
	}
	if got != config.DefaultDistributionBaseURL {
		t.Fatalf("download service = %q, want the node's default %q", got, config.DefaultDistributionBaseURL)
	}
}

func TestSelfCheckReachesNothingOnTheNetwork(t *testing.T) {
	// 192.0.2.0/24 is the documentation range: no host answers on it. A self-check
	// that contacted the download service would not come back here, and the gate it
	// is for would hang instead of answering. The point of the flag is that it reads
	// its configuration and nothing else.
	trial := newTestRoot(t)
	trial.writeConfiguration("DISTRIBUTION_BASE_URL=http://192.0.2.1:9\n")

	got, err := SelfCheck(trial.deps)
	if err != nil {
		t.Fatalf("SelfCheck() error = %v, want the address to be read and nothing fetched", err)
	}
	if got != "http://192.0.2.1:9" {
		t.Fatalf("download service = %q, want the address the configuration names", got)
	}
}

func TestSelfCheckRefusesADownloadServiceThatIsNotAnAddress(t *testing.T) {
	trial := newTestRoot(t)
	trial.writeConfiguration("DISTRIBUTION_BASE_URL=mirror.example.internal\n")

	_, err := SelfCheck(trial.deps)
	if err == nil {
		t.Fatal("SelfCheck() accepted a download service with no scheme")
	}
	for _, want := range []string{"DISTRIBUTION_BASE_URL", "mirror.example.internal"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to name the setting and the value it refused", err)
		}
	}
}

func TestSelfCheckRefusesAConfigurationThatIsNotThere(t *testing.T) {
	trial := newTestRoot(t)

	_, err := SelfCheck(trial.deps)
	if err == nil {
		t.Fatal("SelfCheck() fell back to the default download service on a machine that names none")
	}
	if !strings.Contains(err.Error(), trial.layout.EnvFile) {
		t.Fatalf("err = %v, want it to name the configuration file it could not find", err)
	}
}

func TestSelfCheckRefusesAConfigurationItCannotRead(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any mode, so an unreadable file cannot be made to show here")
	}
	trial := newTestRoot(t)
	trial.writeConfiguration("DISTRIBUTION_BASE_URL=https://mirror.example.internal/releases\n")
	if err := os.Chmod(trial.path(trial.layout.EnvFile), 0o000); err != nil {
		t.Fatal(err)
	}

	_, err := SelfCheck(trial.deps)
	if err == nil {
		t.Fatal("SelfCheck() treated a configuration it could not read as one with nothing in it")
	}
	if !strings.Contains(err.Error(), trial.layout.EnvFile) {
		t.Fatalf("err = %v, want it to name the configuration file it could not read", err)
	}
}

func TestSelfCheckWritesNothingAtAll(t *testing.T) {
	trial := newTestRoot(t)
	trial.writeConfiguration("DISTRIBUTION_BASE_URL=https://mirror.example.internal/releases\n")
	before := entriesUnder(trial.t, trial.path(""))
	if before == nil {
		t.Fatal("the test root could not be listed")
	}

	if _, err := SelfCheck(trial.deps); err != nil {
		t.Fatalf("SelfCheck() error = %v", err)
	}

	after := entriesUnder(trial.t, trial.path(""))
	if strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatalf("the self-check changed the machine:\nbefore:\n%s\nafter:\n%s",
			strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
}

// entriesUnder lists every path under a directory, relative to it, sorted, so two
// listings of the same tree compare as strings.
func entriesUnder(t *testing.T, root string) []string {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == root {
			return nil
		}
		relative, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		paths = append(paths, relative)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return paths
}

// TestRootDownloadsTakeTheProxyRootsConfigurationNames: on a machine whose
// outbound connections go through a forward proxy, the root updater's
// downloads go through the same proxy, read from the configuration file only
// root writes. Without it, a node behind a proxy could never reach the release
// its root-run programs come from.
func TestRootDownloadsTakeTheProxyRootsConfigurationNames(t *testing.T) {
	trial := newTestRoot(t)
	trial.writeConfiguration("DISTRIBUTION_BASE_URL=https://mirror.example.internal/releases\n" +
		"HTTPS_PROXY=http://proxy.example.internal:3128\nNO_PROXY=10.0.0.0/8\n")
	baseURL, proxy, err := rootConfiguration(trial.deps)
	if err != nil {
		t.Fatalf("rootConfiguration: %v", err)
	}
	if baseURL != "https://mirror.example.internal/releases" {
		t.Fatalf("base URL = %q", baseURL)
	}
	if !proxy.InUse() {
		t.Fatal("the proxy the configuration names must reach root's downloads")
	}
	if got := proxy.Address(); !strings.Contains(got, "proxy.example.internal:3128") {
		t.Fatalf("proxy = %q, want the configured one", got)
	}
}

// TestRootDownloadsGoDirectWithoutAProxy: no proxy in the configuration means
// the downloads go straight to the download service.
func TestRootDownloadsGoDirectWithoutAProxy(t *testing.T) {
	trial := newTestRoot(t)
	trial.writeConfiguration("DISTRIBUTION_BASE_URL=https://mirror.example.internal/releases\n")
	_, proxy, err := rootConfiguration(trial.deps)
	if err != nil {
		t.Fatalf("rootConfiguration: %v", err)
	}
	if proxy.InUse() {
		t.Fatal("no proxy was configured, so none may be used")
	}
}

// TestRootRefusesAProxySettingThatIsNotUsable: an unusable proxy setting is
// named with the file it came from, never ignored into a direct connection.
func TestRootRefusesAProxySettingThatIsNotUsable(t *testing.T) {
	trial := newTestRoot(t)
	trial.writeConfiguration("HTTPS_PROXY=ftp://proxy.example.internal:21\n")
	_, _, err := rootConfiguration(trial.deps)
	if err == nil || !strings.Contains(err.Error(), "forward proxy") || !strings.Contains(err.Error(), trial.layout.EnvFile) {
		t.Fatalf("err = %v, want the unusable proxy named with the file", err)
	}
}
