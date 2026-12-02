package config

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

func emptyEnv(string) string { return "" }

func TestLoadDefaults(t *testing.T) {
	settings, err := Load(emptyEnv)
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if !filepath.IsAbs(settings.InferenceNodeDataDirectory) {
		t.Fatalf("data directory %q is not absolute", settings.InferenceNodeDataDirectory)
	}
	if got, want := settings.InferenceNodeDatabasePath, filepath.Join(settings.InferenceNodeDataDirectory, "inference-node.sqlite"); got != want {
		t.Fatalf("database path = %q, want %q", got, want)
	}
	if settings.ConfiguredInferenceNodeID != "" {
		t.Fatalf("configured id = %q, want empty", settings.ConfiguredInferenceNodeID)
	}
	if got, want := len(settings.BootstrapControlPlaneAddresses), 1; got != want {
		t.Fatalf("bootstrap addresses = %v, want one default", settings.BootstrapControlPlaneAddresses)
	}
	if got, want := settings.Version, version.StableReleaseVersion; got != want {
		t.Fatalf("version = %q, want the compiled-in release identity %q", got, want)
	}
	if settings.BootID == "" {
		t.Fatal("boot id is empty")
	}
	if settings.InferenceNodeDisplayName == "" {
		t.Fatal("display name is empty")
	}
	if settings.ReconnectInitialSeconds != 1 || settings.ReconnectMaxSeconds != 10 || settings.SameEndpointRetryCount != 3 {
		t.Fatalf("reconnect defaults changed: %+v", settings)
	}
	// The model-weight download worker count defaults to 2.
	if settings.ModelWeightsMaxConcurrentDownloads != 2 {
		t.Fatalf("model weight max concurrent downloads = %d, want 2", settings.ModelWeightsMaxConcurrentDownloads)
	}
}

func TestLoadModelWeightsMaxConcurrentDownloads(t *testing.T) {
	settings, err := Load(func(name string) string {
		if name == "MODEL_WEIGHTS_MAX_CONCURRENT_DOWNLOADS" {
			return "5"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if settings.ModelWeightsMaxConcurrentDownloads != 5 {
		t.Fatalf("model weight max concurrent downloads = %d, want 5", settings.ModelWeightsMaxConcurrentDownloads)
	}

	// A value below one is refused with the setting named.
	_, err = Load(func(name string) string {
		if name == "MODEL_WEIGHTS_MAX_CONCURRENT_DOWNLOADS" {
			return "0"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "MODEL_WEIGHTS_MAX_CONCURRENT_DOWNLOADS") {
		t.Fatalf("error = %v, want the setting named in the refusal", err)
	}
}

func TestLoadBlankPathSettingsMeanDefault(t *testing.T) {
	settings, err := Load(func(name string) string {
		if name == "INFERENCE_NODE_DATA_DIRECTORY" {
			return "   "
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load() error = %v, want nil (blank means default)", err)
	}
	if got, want := settings.InferenceNodeDataDirectory, defaultDataDirectory(); got != want {
		t.Fatalf("data directory = %q, want default %q", got, want)
	}
}

func TestLoadRefusesRelativePaths(t *testing.T) {
	for _, name := range []string{"INFERENCE_NODE_DATA_DIRECTORY", "INFERENCE_NODE_DATABASE_PATH"} {
		_, err := Load(func(env string) string {
			if env == name {
				return "state/inference-node.sqlite"
			}
			return ""
		})
		if err == nil || !strings.Contains(err.Error(), "must be an absolute path") {
			t.Fatalf("%s: error = %v, want an absolute-path refusal", name, err)
		}
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s: error = %v, want it to name the setting", name, err)
		}
	}
}

func TestLoadParsesConfiguredIdentity(t *testing.T) {
	const input = "F1FF3C16-CD5B-460D-8816-E3CB9A15A18B"
	settings, err := Load(func(env string) string {
		if env == "INFERENCE_NODE_ID" {
			return input
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if got, want := settings.ConfiguredInferenceNodeID, "f1ff3c16-cd5b-460d-8816-e3cb9a15a18b"; got != want {
		t.Fatalf("configured id = %q, want canonical %q", got, want)
	}
}

func TestLoadBlankConfiguredIdentityMeansUnset(t *testing.T) {
	settings, err := Load(func(env string) string {
		if env == "INFERENCE_NODE_ID" {
			return "  "
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if settings.ConfiguredInferenceNodeID != "" {
		t.Fatalf("configured id = %q, want empty", settings.ConfiguredInferenceNodeID)
	}
}

func TestLoadRefusesInvalidConfiguredIdentity(t *testing.T) {
	_, err := Load(func(env string) string {
		if env == "INFERENCE_NODE_ID" {
			return "not-a-uuid"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "must be a UUID such as") {
		t.Fatalf("error = %v, want a UUID refusal that shows the expected shape", err)
	}
}

func TestLoadParsesBootstrapAddresses(t *testing.T) {
	settings, err := Load(func(env string) string {
		if env == "BOOTSTRAP_CONTROL_PLANE_ADDRESSES" {
			return "127.0.0.1, 10.0.0.5:8443 ,,fd00::250,[fd00::251]:9443"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	// Each a machine on its inference port: 443 unless named, IPv6 bracketed.
	want := []string{"127.0.0.1:443", "10.0.0.5:8443", "[fd00::250]:443", "[fd00::251]:9443"}
	if strings.Join(settings.BootstrapControlPlaneAddresses, "|") != strings.Join(want, "|") {
		t.Fatalf("bootstrap addresses = %v, want %v", settings.BootstrapControlPlaneAddresses, want)
	}
}

func TestLoadRefusesABootstrapAddressWithAScheme(t *testing.T) {
	_, err := Load(func(env string) string {
		if env == "BOOTSTRAP_CONTROL_PLANE_ADDRESSES" {
			return "https://192.168.0.250"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "BOOTSTRAP_CONTROL_PLANE_ADDRESSES") ||
		!strings.Contains(err.Error(), "without a scheme") {
		t.Fatalf("error = %v, want the address refusal naming the setting", err)
	}
}

func TestLoadRefusesEmptyBootstrapAddresses(t *testing.T) {
	_, err := Load(func(env string) string {
		if env == "BOOTSTRAP_CONTROL_PLANE_ADDRESSES" {
			return " , ,"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("error = %v, want an empty-bootstrap refusal", err)
	}
}

func TestLoadRefusesInvalidReconnectSettings(t *testing.T) {
	for name, value := range map[string]string{
		"RECONNECT_INITIAL_SECONDS": "0",
		"RECONNECT_MAX_SECONDS":     "-5",
		"SAME_ENDPOINT_RETRY_COUNT": "0",
	} {
		_, err := Load(func(env string) string {
			if env == name {
				return value
			}
			return ""
		})
		if err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("%s=%s: error = %v, want a refusal naming the setting", name, value, err)
		}
	}
}

func TestLoadUsesReportedVersion(t *testing.T) {
	settings, err := Load(func(env string) string {
		if env == "APP_VERSION" {
			return "3.1.0-test"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if got, want := settings.Version, "3.1.0-test"; got != want {
		t.Fatalf("version = %q, want %q", got, want)
	}
}

func TestLoadDistributionSettings(t *testing.T) {
	settings, err := Load(emptyEnv)
	if err != nil {
		t.Fatalf("Load() error = %v, want nil", err)
	}
	if got, want := settings.DistributionBaseURL, DefaultDistributionBaseURL; got != want {
		t.Fatalf("distribution base URL default = %q, want %q", got, want)
	}
	if settings.LifecycleManagerInstallRoot != "" {
		t.Fatalf("install root default = %q, want empty (derived from the executable)", settings.LifecycleManagerInstallRoot)
	}

	settings, err = Load(func(env string) string {
		switch env {
		case "DISTRIBUTION_BASE_URL":
			return "https://mirror.example.com "
		case "LIFECYCLE_MANAGER_INSTALL_ROOT":
			return "/opt/onprem-ai/inference-node"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load() with overrides error = %v, want nil", err)
	}
	if got, want := settings.DistributionBaseURL, "https://mirror.example.com"; got != want {
		t.Fatalf("distribution base URL override = %q, want %q (trimmed)", got, want)
	}
	if got, want := settings.LifecycleManagerInstallRoot, "/opt/onprem-ai/inference-node"; got != want {
		t.Fatalf("install root override = %q, want %q", got, want)
	}

	_, err = Load(func(env string) string {
		if env == "DISTRIBUTION_BASE_URL" {
			return "not-a-url"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "DISTRIBUTION_BASE_URL") {
		t.Fatalf("a malformed distribution base URL must be refused with the setting named, got %v", err)
	}
}

func TestLoadDockerSettingsDefaults(t *testing.T) {
	settings, err := Load(emptyEnv)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got, want := settings.DockerAPIMinimumVersion, "1.44"; got != want {
		t.Fatalf("docker api minimum version = %q, want %q", got, want)
	}
	if got, want := settings.DockerProbeTimeoutSeconds, 5.0; got != want {
		t.Fatalf("docker probe timeout = %v, want %v", got, want)
	}
	if got, want := settings.DockerVerificationImage, defaultDockerVerificationImage; got != want {
		t.Fatalf("docker verification image = %q, want the pinned default", got)
	}
}

func TestLoadDockerSettingsFromTheEnvironment(t *testing.T) {
	pinned := "registry.example.com/busybox:1.36.1@sha256:" + strings.Repeat("a", 64)
	settings, err := Load(func(name string) string {
		switch name {
		case "DOCKER_API_MINIMUM_VERSION":
			return "1.46"
		case "DOCKER_PROBE_TIMEOUT_SECONDS":
			return "8"
		case "DOCKER_VERIFICATION_IMAGE":
			return pinned
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got, want := settings.DockerAPIMinimumVersion, "1.46"; got != want {
		t.Fatalf("docker api minimum version = %q, want %q", got, want)
	}
	if got, want := settings.DockerProbeTimeoutSeconds, 8.0; got != want {
		t.Fatalf("docker probe timeout = %v, want %v", got, want)
	}
	if got, want := settings.DockerVerificationImage, pinned; got != want {
		t.Fatalf("docker verification image = %q, want %q", got, want)
	}
}

func TestLoadRefusesInvalidDockerSettings(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  string
	}{
		{"DOCKER_API_MINIMUM_VERSION", "1.44-beta", "is not a Docker API version"},
		{"DOCKER_API_MINIMUM_VERSION", "1.x", "is not a Docker API version"},
		{"DOCKER_VERIFICATION_IMAGE", "busybox:latest", "must include a tag and sha256 digest"},
		{"DOCKER_VERIFICATION_IMAGE", "busybox@sha256:" + strings.Repeat("a", 64), "must include a tag and sha256 digest"},
		{"DOCKER_VERIFICATION_IMAGE", "busybox:1.36.1@sha256:SHORT", "must include a tag and sha256 digest"},
		{"DOCKER_PROBE_TIMEOUT_SECONDS", "0", "must be a number greater than 0"},
	}
	for _, c := range cases {
		_, err := Load(func(env string) string {
			if env == c.name {
				return c.value
			}
			return ""
		})
		if err == nil || !strings.Contains(err.Error(), c.name) || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s=%q: error = %v, want a refusal naming the setting and %q", c.name, c.value, err, c.want)
		}
	}
}

func TestLoadExecutionClassOverride(t *testing.T) {
	// The default is "auto": the Docker runtime probe decides which
	// execution class this node declares.
	settings, err := Load(emptyEnv)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got, want := settings.ExecutionClassOverride, defaultExecutionClassOverride; got != want {
		t.Fatalf("execution class override = %q, want %q", got, want)
	}

	// Every permitted value is accepted as-is.
	for _, permitted := range permittedExecutionClassOverrides {
		settings, err := Load(func(name string) string {
			if name == "EXECUTION_CLASS" {
				return permitted
			}
			return ""
		})
		if err != nil {
			t.Fatalf("EXECUTION_CLASS=%q: error = %v, want accepted", permitted, err)
		}
		if got := settings.ExecutionClassOverride; got != permitted {
			t.Fatalf("execution class override = %q, want %q", got, permitted)
		}
	}

	// An unrecognized value fails startup naming the value and the
	// permitted set.
	_, err = Load(func(name string) string {
		if name == "EXECUTION_CLASS" {
			return "Container"
		}
		return ""
	})
	if err == nil {
		t.Fatal("EXECUTION_CLASS=Container: error = nil, want a refusal")
	}
	for _, want := range []string{
		"EXECUTION_CLASS",
		"Container",
		"is not a recognized execution-class override",
		"auto",
		"container",
		"direct-process",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want it to name %q", err.Error(), want)
		}
	}
}

// The model-storage timeouts are TWO values: 30s per model-storage REQUEST
// over the management stream (a file listing or an access grant), and 60s
// per direct HTTP call to object storage through a signed URL (metadata
// reads and ranged chunk downloads).
func TestModelStorageTimeoutsAreTheTwoValues(t *testing.T) {
	settings, err := Load(emptyEnv)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got, want := settings.ModelStorageRequestTimeoutSeconds, 30.0; got != want {
		t.Fatalf("model storage request timeout = %v, want the default %v", got, want)
	}
	if got, want := settings.ModelStorageHTTPTimeoutSeconds, 60.0; got != want {
		t.Fatalf("model storage http timeout = %v, want the default %v", got, want)
	}

	// Both are separate settings, overridable separately.
	settings, err = Load(func(name string) string {
		switch name {
		case "MODEL_STORAGE_REQUEST_TIMEOUT_SECONDS":
			return "17"
		case "MODEL_STORAGE_HTTP_TIMEOUT_SECONDS":
			return "91"
		}
		return ""
	})
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got, want := settings.ModelStorageRequestTimeoutSeconds, 17.0; got != want {
		t.Fatalf("model storage request timeout = %v, want the override %v", got, want)
	}
	if got, want := settings.ModelStorageHTTPTimeoutSeconds, 91.0; got != want {
		t.Fatalf("model storage http timeout = %v, want the override %v", got, want)
	}

	// A non-positive value is refused, both settings.
	for _, name := range []string{"MODEL_STORAGE_REQUEST_TIMEOUT_SECONDS", "MODEL_STORAGE_HTTP_TIMEOUT_SECONDS"} {
		_, err := Load(func(env string) string {
			if env == name {
				return "0"
			}
			return ""
		})
		if err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "greater than 0") {
			t.Fatalf("%s=0: error = %v, want a refusal naming the setting", name, err)
		}
	}
}

// TestAnOrdinaryNodeIsNeverADevelopmentCheckoutByDefault: the development
// checkout is an explicit opt-in the development launcher sets. Without it
// a node is ordinary and accepts updates and restarts -- an installed node
// wrongly read as a development checkout would refuse the very update that
// fixes it.
func TestAnOrdinaryNodeIsNeverADevelopmentCheckoutByDefault(t *testing.T) {
	settings, err := Load(emptyEnv)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if settings.DevelopmentCheckout {
		t.Fatal("a node without INFERENCE_NODE_DEVELOPMENT_CHECKOUT reads as a development checkout")
	}
	settings, err = Load(func(name string) string {
		if name == "INFERENCE_NODE_DEVELOPMENT_CHECKOUT" {
			return "1"
		}
		return ""
	})
	if err != nil || !settings.DevelopmentCheckout {
		t.Fatalf("INFERENCE_NODE_DEVELOPMENT_CHECKOUT=1: DevelopmentCheckout = %v, err = %v; want true", settings.DevelopmentCheckout, err)
	}
}

// TestAnUnrecognizedDevelopmentCheckoutValueIsRefused: a value other than 1
// (a typo, "true", "0") is refused with the next step rather than guessed,
// so no spelling can quietly switch an installed node's updates off.
func TestAnUnrecognizedDevelopmentCheckoutValueIsRefused(t *testing.T) {
	for _, value := range []string{"true", "0", "yes", "2"} {
		_, err := Load(func(name string) string {
			if name == "INFERENCE_NODE_DEVELOPMENT_CHECKOUT" {
				return value
			}
			return ""
		})
		if err == nil || !strings.Contains(err.Error(), "must be 1 or unset") ||
			!strings.Contains(err.Error(), "remove it from the service configuration") {
			t.Fatalf("INFERENCE_NODE_DEVELOPMENT_CHECKOUT=%q: error = %v, want the refusal with its next step", value, err)
		}
	}
}

// TestLoadReadsTheForwardProxyInBothSpellings: HTTPS_PROXY and NO_PROXY, or
// their lower-case spellings, from the environment or the configuration file
// (which withConfigurationFile folds into the same getenv); an empty
// HTTPS_PROXY means no proxy, and a malformed one refuses startup without
// repeating the password.
func TestLoadReadsTheForwardProxyInBothSpellings(t *testing.T) {
	settings, err := Load(emptyEnv)
	if err != nil || settings.OutboundProxy == nil || settings.OutboundProxy.InUse() {
		t.Fatalf("without the settings: %+v, %v; want a proxy not in use", settings.OutboundProxy, err)
	}
	for _, names := range [][2]string{{"HTTPS_PROXY", "NO_PROXY"}, {"https_proxy", "no_proxy"}} {
		settings, err := Load(func(name string) string {
			switch name {
			case names[0]:
				return "http://proxyuser:___probe___secret@10.0.0.9:3128"
			case names[1]:
				return "10.0.0.1"
			}
			return ""
		})
		if err != nil {
			t.Fatal(err)
		}
		proxy := settings.OutboundProxy
		if !proxy.InUse() || proxy.Address() != "http://[REDACTED]@10.0.0.9:3128" || proxy.NoProxy() != "10.0.0.1" {
			t.Fatalf("%v: proxy = %q %q", names, proxy.Address(), proxy.NoProxy())
		}
	}
	_, err = Load(func(name string) string {
		if name == "HTTPS_PROXY" {
			return "socks5://proxyuser:___probe___secret@10.0.0.9:1080"
		}
		return ""
	})
	if err == nil || !strings.Contains(err.Error(), "HTTPS_PROXY") || strings.Contains(err.Error(), "___probe___secret") {
		t.Fatalf("error = %v, want the setting named and the password left out", err)
	}
}

// TestTheRetiredDefaultDownloadAddressReadsAsTheCurrentOne: a node whose
// configuration still names the default before 5.0 downloads from the current
// default, the same releases; a mirror is read as it is.
func TestTheRetiredDefaultDownloadAddressReadsAsTheCurrentOne(t *testing.T) {
	for stored, want := range map[string]string{
		"":                                DefaultDistributionBaseURL,
		"https://license.api.onprem.ai":   DefaultDistributionBaseURL,
		"https://license.api.onprem.ai/":  DefaultDistributionBaseURL,
		"https://mirror.example.internal": "https://mirror.example.internal",
	} {
		got, err := ResolveDistributionBaseURL(func(string) string { return stored })
		if err != nil || got != want {
			t.Fatalf("ResolveDistributionBaseURL(%q) = %q, %v; want %q", stored, got, err, want)
		}
	}
}
