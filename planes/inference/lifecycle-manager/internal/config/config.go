// Package config loads and validates the inference node's settings from the
// process environment. Validation errors are operator-facing and keep that
// wording.
package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	transport "github.com/onprem-ai/platform/contracts/transport/go"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/controlplaneaddress"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/machineroots"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/platform"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// defaultControlPlaneAddress is the default control plane address: a control
// plane on the Docker host.
const defaultControlPlaneAddress = "host.docker.internal"

// DefaultSoftwareReleaseURL is the license server's download service: the
// one place the distribution endpoint is named, overridable with
// SOFTWARE_RELEASE_URL for a mirror.
const DefaultSoftwareReleaseURL = "https://get.onprem.ai"

// RetiredSoftwareReleaseURL is the download address releases before 5.0
// named as their default. It serves the same files; a configuration that
// names it is read as DefaultSoftwareReleaseURL, and the next install or
// update removes the line, as it never writes the default.
const RetiredSoftwareReleaseURL = "https://license.api.onprem.ai"

// defaultDockerVerificationImage is the default: the smallest pinned busybox,
// so full Docker verification pulls by digest exactly as it will for a
// multi-gigabyte engine image.
const defaultDockerVerificationImage = "busybox:1.36.1@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"

// defaultExecutionClassOverride is the default, "auto": the Docker runtime
// probe decides which execution class this node declares.
const defaultExecutionClassOverride = "auto"

// permittedExecutionClassOverrides is the set of recognized execution-class
// overrides, kept sorted so the refusal message lists them in sorted order.
var permittedExecutionClassOverrides = []string{"auto", "container", "direct-process"}

// Settings is the validated configuration of one inference node process.
type Settings struct {
	// InferenceNodeDataDirectory is this inference node's data directory. It is
	// always absolute.
	InferenceNodeDataDirectory string
	// InferenceNodeCacheDirectory is this inference node's cache directory:
	// what it may lose at any time and download again (the update cache).
	// Always absolute.
	InferenceNodeCacheDirectory string
	// MachineIdentityFilePath is the file the root-run machine identity
	// helper writes once per boot with the identity facts that need
	// privilege to read; empty where no helper exists (macOS, Windows).
	MachineIdentityFilePath string
	// InferenceNodeDatabasePath is the authoritative SQLite database. Derived
	// from the data directory when not configured. Always absolute.
	InferenceNodeDatabasePath string
	// ConfiguredInferenceNodeID is the operator-configured identity, canonical
	// UUID text, or empty when unset (the node then generates or reuses its own).
	ConfiguredInferenceNodeID string
	// InferenceNodeDisplayName is the name an operator sees for this node.
	InferenceNodeDisplayName string
	// BootID identifies the current boot of this host.
	BootID string
	// ControlPlaneAddresses lists the control-plane machines, as
	// dialable host:port on their inference port (443 when an address names
	// none), tried before any discovered topology exists.
	ControlPlaneAddresses []string
	// Version is the version this process reports about itself: the
	// compiled-in release identity, overridable for development trees through
	// APP_VERSION.
	Version string
	// HardwareDisplayName overrides the operator-facing hardware name only.
	HardwareDisplayName string
	// TelemetryIntervalSeconds is the telemetry message cadence.
	TelemetryIntervalSeconds float64
	// ErrorReportPackageUploadBytesPerSecond is the most bytes per second this
	// node uses to send its error report packages to the control plane, all of
	// them together (ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND). Packages
	// travel by themselves soon after each failure; the cap keeps them from
	// competing with inference traffic for the uplink. The node keeps each
	// package until the control plane holds it, and an upload cut by a restart
	// resumes where it stopped. At least 100,000: there is no "off", because a
	// package that stays on the node is lost with it.
	ErrorReportPackageUploadBytesPerSecond int64
	// TransferProgressIntervalSeconds is how often workload observations
	// (model weight downloads, model image pulls, replica statuses) are
	// polled and reported to the control plane. The default is 2.
	TransferProgressIntervalSeconds float64
	// ModelStorageRequestTimeoutSeconds bounds each model-storage REQUEST
	// round trip over the management stream (a file listing or an access
	// grant). The default is 30 seconds.
	ModelStorageRequestTimeoutSeconds float64
	// ModelStorageHTTPTimeoutSeconds bounds each direct HTTP call to object
	// storage through a signed URL (metadata reads and ranged chunk
	// downloads). The default is 60; the REQUEST timeout above is the
	// separate 30.
	ModelStorageHTTPTimeoutSeconds float64
	// ModelWeightsMaxConcurrentDownloads is how many model weight downloads
	// run at once; the default is 2.
	ModelWeightsMaxConcurrentDownloads int
	// VmagentExecutablePath is where the pinned vmagent binary lives; empty
	// means the node cannot start metrics forwarding and says so when remote
	// write is first requested.
	VmagentExecutablePath string
	// SoftwareReleaseURL is the license server's download service the
	// updater resolves releases from. Configuration, never a hardcoded
	// artifact path: overridable for a mirror, and every error names it.
	SoftwareReleaseURL string
	// DevelopmentCheckout is set only by the development launcher
	// (dev/run-dev.sh), which is the one thing that knows it runs this
	// node from a checkout: nothing starts such a node again after it
	// exits, so it refuses software updates and restarts from the control
	// plane. It is never inferred -- not from the executable's location, a
	// symlink or a missing service manager -- because an installed node
	// read as a development checkout would refuse the very update that
	// fixes it. Absent means an ordinary node.
	DevelopmentCheckout bool
	// LifecycleManagerInstallRoot is the directory holding the side-by-side
	// lifecycle manager version directories and the `current` symlink.
	// Empty means the updater derives it from the running executable's
	// resolved location (the executable runs through the symlink).
	LifecycleManagerInstallRoot string
	// ReconnectInitialSeconds is the initial backoff between failed
	// connection cycles.
	ReconnectInitialSeconds float64
	// ReconnectMaxSeconds caps the backoff between failed connection cycles.
	ReconnectMaxSeconds float64
	// SameEndpointRetryCount is how many times the last connected endpoint is
	// tried first before the remaining candidates.
	SameEndpointRetryCount int
	// DockerAPIMinimumVersion is the minimum Docker Engine API version this
	// node talks to; an older daemon is refused by the runtime probe.
	DockerAPIMinimumVersion string
	// DockerProbeTimeoutSeconds bounds each Docker API call the runtime probe
	// and the full container verification make.
	DockerProbeTimeoutSeconds float64
	// DockerVerificationImage is the pinned image the full Docker container
	// verification runs. Always a reference with a tag and a sha256 digest.
	DockerVerificationImage string
	// DcgmExporterImage is the pinned DCGM health monitoring container image.
	// Blank means dcgm's own pinned default (the image the GPU observability
	// research verified live); when set it must be a reference with a tag
	// and a sha256 digest, validated exactly like the verification image.
	DcgmExporterImage string
	// DcgmScrapeIntervalSeconds is how often the DCGM health monitoring
	// container is scraped; the default is 30.
	DcgmScrapeIntervalSeconds float64
	// DcgmScrapeTimeoutSeconds bounds one DCGM metrics scrape.
	DcgmScrapeTimeoutSeconds float64
	// ExecutionClassOverride pins the execution class this node declares
	// instead of letting the Docker runtime probe decide: "auto" (the
	// probe decides), "container", or "direct-process". The combination
	// with the probe's verdict lives in one place,
	// containers.DeclaredExecutionClass.
	ExecutionClassOverride string
	// OutboundProxy is the forward proxy every outbound connection takes
	// (HTTPS_PROXY or https_proxy, NO_PROXY or no_proxy, from the
	// configuration file); never nil, and not in use when HTTPS_PROXY is
	// empty.
	OutboundProxy *outboundproxy.Proxy
	// Getenv is the source these settings were read from: the process
	// environment for the service, and for an operator command typed at a
	// shell the environment with the installed node's configuration file
	// beneath it. A component that resolves a setting of its own (the
	// Docker socket candidates read CONTAINER_ADMISSION_CONTROL_SOCKET_PATH) reads it
	// from here, so a command sees the same configuration the service runs
	// with rather than only what the shell happened to export.
	Getenv func(string) string
}

// Load reads the environment through getenv and validates it. A blank path
// setting means "use the default", never the working directory; a relative
// path is refused because this node's service, its error report collector,
// and an operator's command line would each resolve it differently.
func Load(getenv func(string) string) (Settings, error) {
	return LoadWithProxyFrom(getenv, outboundproxy.ConfigurationFile)
}

// LoadWithProxyFrom is Load for a configuration whose proxy variables were
// read from proxySource, which every refusal of one names.
func LoadWithProxyFrom(getenv func(string) string, proxySource outboundproxy.Source) (Settings, error) {
	getenv = withEarlierNames(getenv)
	settings := Settings{
		Getenv:                   getenv,
		InferenceNodeDisplayName: hostnameOrDefault(),
		ReconnectInitialSeconds:  1,
		ReconnectMaxSeconds:      transport.MaxRetryCeiling.Seconds(),
		SameEndpointRetryCount:   3,
	}

	dataDirectory := strings.TrimSpace(getenv("INFERENCE_NODE_DATA_DIRECTORY"))
	if dataDirectory == "" {
		dataDirectory = defaultDataDirectory()
	}
	if !filepath.IsAbs(dataDirectory) {
		return settings, fmt.Errorf(
			"INFERENCE_NODE_DATA_DIRECTORY=%q must be an absolute path; this inference "+
				"node's service, each error report collector and the command line would "+
				"each resolve a relative path against a different working directory",
			dataDirectory,
		)
	}
	settings.InferenceNodeDataDirectory = filepath.Clean(dataDirectory)

	cacheDirectory := strings.TrimSpace(getenv("INFERENCE_NODE_CACHE_DIRECTORY"))
	if cacheDirectory == "" {
		cacheDirectory = defaultCacheDirectory()
	}
	if !filepath.IsAbs(cacheDirectory) {
		return settings, fmt.Errorf(
			"INFERENCE_NODE_CACHE_DIRECTORY=%q must be an absolute path; this inference "+
				"node's service and the command line would each resolve a relative path "+
				"against a different working directory",
			cacheDirectory,
		)
	}
	settings.InferenceNodeCacheDirectory = filepath.Clean(cacheDirectory)

	settings.MachineIdentityFilePath = strings.TrimSpace(getenv("MACHINE_IDENTITY_FILE"))
	if settings.MachineIdentityFilePath == "" {
		settings.MachineIdentityFilePath = SystemMachineIdentityFilePath(runtime.GOOS)
	}

	databasePath := strings.TrimSpace(getenv("INFERENCE_NODE_DATABASE_PATH"))
	if databasePath == "" {
		databasePath = filepath.Join(settings.InferenceNodeDataDirectory, "inference-node.sqlite")
	}
	if !filepath.IsAbs(databasePath) {
		return settings, fmt.Errorf(
			"INFERENCE_NODE_DATABASE_PATH=%q must be an absolute path; this inference "+
				"node's service, each error report collector and the command line would "+
				"each resolve a relative path against a different working directory",
			databasePath,
		)
	}
	settings.InferenceNodeDatabasePath = filepath.Clean(databasePath)

	// A blank INFERENCE_NODE_ID means unset, so the node generates or reuses
	// its own identity rather than failing over an env-file interpolation.
	configuredID := strings.TrimSpace(getenv("INFERENCE_NODE_ID"))
	if configuredID != "" {
		parsed, err := uuid.Parse(configuredID)
		if err != nil {
			return settings, fmt.Errorf(
				"INFERENCE_NODE_ID must be a UUID such as "+
					"'f1ff3c16-cd5b-460d-8816-e3cb9a15a18b', but is %q (%v)",
				configuredID, err,
			)
		}
		settings.ConfiguredInferenceNodeID = parsed.String()
	}

	if displayName := strings.TrimSpace(getenv("INFERENCE_NODE_DISPLAY_NAME")); displayName != "" {
		settings.InferenceNodeDisplayName = displayName
	}

	bootID := strings.TrimSpace(getenv("BOOT_ID"))
	if bootID == "" {
		var warning string
		bootID, warning = platform.BootID()
		if warning != "" {
			fmt.Fprintln(os.Stderr, "warning: "+warning)
		}
	}
	settings.BootID = bootID

	controlPlaneAddresses := strings.TrimSpace(getenv("CONTROL_PLANE_ADDRESSES"))
	if controlPlaneAddresses == "" {
		controlPlaneAddresses = defaultControlPlaneAddress
	}
	parsedAddresses, err := controlplaneaddress.ParseList(controlPlaneAddresses)
	if err != nil {
		return settings, fmt.Errorf("CONTROL_PLANE_ADDRESSES: %w", err)
	}
	if len(parsedAddresses) == 0 {
		return settings, fmt.Errorf("CONTROL_PLANE_ADDRESSES must not be empty")
	}
	settings.ControlPlaneAddresses = parsedAddresses

	if versionOverride := strings.TrimSpace(getenv("APP_VERSION")); versionOverride != "" {
		settings.Version = versionOverride
	} else {
		// A built artifact compiles the release identity in; APP_VERSION is the
		// development-tree override stamped by dev/build-version.sh.
		settings.Version = version.StableReleaseVersion
	}

	if hardwareName := strings.TrimSpace(getenv("INFERENCE_NODE_HARDWARE_DISPLAY_NAME")); hardwareName != "" {
		settings.HardwareDisplayName = hardwareName
	}

	telemetryInterval, err := positiveFloatSetting(getenv, "TELEMETRY_INTERVAL_SECONDS", 3)
	if err != nil {
		return settings, err
	}
	settings.TelemetryIntervalSeconds = telemetryInterval

	packageUploadRate, err := atLeastInt64Setting(
		getenv, "ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND",
		defaultErrorReportPackageUploadBytesPerSecond, minimumErrorReportPackageUploadBytesPerSecond)
	if err != nil {
		return settings, err
	}
	settings.ErrorReportPackageUploadBytesPerSecond = packageUploadRate

	transferProgressInterval, err := positiveFloatSetting(getenv, "TRANSFER_PROGRESS_INTERVAL_SECONDS", 2)
	if err != nil {
		return settings, err
	}
	settings.TransferProgressIntervalSeconds = transferProgressInterval

	modelStorageRequestTimeout, err := positiveFloatSetting(getenv, "MODEL_STORAGE_REQUEST_TIMEOUT_SECONDS", 30)
	if err != nil {
		return settings, err
	}
	settings.ModelStorageRequestTimeoutSeconds = modelStorageRequestTimeout

	modelStorageHTTPTimeout, err := positiveFloatSetting(getenv, "MODEL_STORAGE_HTTP_TIMEOUT_SECONDS", 60)
	if err != nil {
		return settings, err
	}
	settings.ModelStorageHTTPTimeoutSeconds = modelStorageHTTPTimeout

	modelWeightsMaxConcurrent, err := atLeastOneIntSetting(getenv, "MODEL_WEIGHTS_MAX_CONCURRENT_DOWNLOADS", 2)
	if err != nil {
		return settings, err
	}
	settings.ModelWeightsMaxConcurrentDownloads = modelWeightsMaxConcurrent

	settings.VmagentExecutablePath = strings.TrimSpace(getenv("VMAGENT_EXECUTABLE"))

	settings.SoftwareReleaseURL, err = ResolveSoftwareReleaseURL(getenv)
	if err != nil {
		return settings, err
	}
	settings.LifecycleManagerInstallRoot = strings.TrimSpace(getenv("LIFECYCLE_MANAGER_INSTALL_ROOT"))

	switch developmentCheckout := strings.TrimSpace(getenv("INFERENCE_NODE_DEVELOPMENT_CHECKOUT")); developmentCheckout {
	case "":
	case "1":
		settings.DevelopmentCheckout = true
	default:
		return settings, fmt.Errorf(
			"INFERENCE_NODE_DEVELOPMENT_CHECKOUT must be 1 or unset (got %q); only the development launcher sets it. "+
				"On an installed inference node, remove it from the configuration file and run "+operatormessage.ConfigApplyCommand,
			developmentCheckout)
	}

	reconnectInitial, err := positiveFloatSetting(getenv, "RECONNECT_INITIAL_SECONDS", settings.ReconnectInitialSeconds)
	if err != nil {
		return settings, err
	}
	settings.ReconnectInitialSeconds = reconnectInitial

	reconnectMax, err := positiveFloatSetting(getenv, "RECONNECT_MAX_SECONDS", settings.ReconnectMaxSeconds)
	if err != nil {
		return settings, err
	}
	settings.ReconnectMaxSeconds = reconnectMax

	sameEndpointRetry, err := atLeastOneIntSetting(getenv, "SAME_ENDPOINT_RETRY_COUNT", settings.SameEndpointRetryCount)
	if err != nil {
		return settings, err
	}
	settings.SameEndpointRetryCount = sameEndpointRetry

	// The Docker settings. The socket itself is not configured here: the
	// probe and the client resolve it through one discovery (configured
	// override, DOCKER_HOST, then the standard locations), so there is a
	// single source for what the node dials.
	settings.DockerAPIMinimumVersion = strings.TrimSpace(getenv("DOCKER_API_MINIMUM_VERSION"))
	if settings.DockerAPIMinimumVersion == "" {
		settings.DockerAPIMinimumVersion = "1.44"
	}
	if _, ok := parseDottedVersion(settings.DockerAPIMinimumVersion); !ok {
		return settings, fmt.Errorf(
			"DOCKER_API_MINIMUM_VERSION=%q is not a Docker API version; "+
				"expected dot-separated integers, for example '1.44'",
			settings.DockerAPIMinimumVersion,
		)
	}

	dockerProbeTimeout, err := positiveFloatSetting(getenv, "DOCKER_PROBE_TIMEOUT_SECONDS", 5)
	if err != nil {
		return settings, err
	}
	settings.DockerProbeTimeoutSeconds = dockerProbeTimeout

	settings.DockerVerificationImage = strings.TrimSpace(getenv("DOCKER_VERIFICATION_IMAGE"))
	if settings.DockerVerificationImage == "" {
		settings.DockerVerificationImage = defaultDockerVerificationImage
	}
	if !pinnedImageReferencePattern.MatchString(settings.DockerVerificationImage) {
		return settings, fmt.Errorf(
			"DOCKER_VERIFICATION_IMAGE must include a tag and sha256 digest, for example " +
				"registry.example/busybox:1.36.1@sha256:<64 lowercase hexadecimal characters>",
		)
	}

	// The DCGM health monitoring settings: the image is optional (blank
	// means dcgm's own pinned default, resolved by dcgm.ExporterImageOrDefault
	// so the default lives in one place with the package that runs it), but
	// a set value must be pinned exactly like the verification image.
	settings.DcgmExporterImage = strings.TrimSpace(getenv("DCGM_EXPORTER_IMAGE"))
	if settings.DcgmExporterImage != "" &&
		!pinnedImageReferencePattern.MatchString(settings.DcgmExporterImage) {
		return settings, fmt.Errorf(
			"DCGM_EXPORTER_IMAGE must include a tag and sha256 digest, for example " +
				"registry.example/dcgm-exporter:4.8.3@sha256:<64 lowercase hexadecimal characters>",
		)
	}

	dcgmScrapeInterval, err := positiveFloatSetting(getenv, "DCGM_SCRAPE_INTERVAL_SECONDS", 30)
	if err != nil {
		return settings, err
	}
	settings.DcgmScrapeIntervalSeconds = dcgmScrapeInterval

	dcgmScrapeTimeout, err := positiveFloatSetting(getenv, "DCGM_SCRAPE_TIMEOUT_SECONDS", 5)
	if err != nil {
		return settings, err
	}
	settings.DcgmScrapeTimeoutSeconds = dcgmScrapeTimeout

	// EXECUTION_CLASS pins the execution class instead of letting the Docker
	// probe decide. A value outside the permitted set refuses startup naming
	// the value and the set; a blank value means the setting is unset, so the
	// probe decides.
	settings.ExecutionClassOverride = strings.TrimSpace(getenv("EXECUTION_CLASS"))
	if settings.ExecutionClassOverride == "" {
		settings.ExecutionClassOverride = defaultExecutionClassOverride
	}
	if !slices.Contains(permittedExecutionClassOverrides, settings.ExecutionClassOverride) {
		return settings, fmt.Errorf(
			"EXECUTION_CLASS=%q is not a recognized execution-class override; must be one of %s",
			settings.ExecutionClassOverride, renderPermittedExecutionClassOverrides(),
		)
	}

	outboundProxy, err := ResolveOutboundProxyFrom(proxySource, getenv)
	if err != nil {
		return settings, err
	}
	settings.OutboundProxy = outboundProxy

	return settings, nil
}

// ResolveSoftwareReleaseURL is the download service one configuration
// names: SOFTWARE_RELEASE_URL, or DefaultSoftwareReleaseURL when the
// configuration leaves it blank or names the retired default. It is the whole of the setting's rule, so
// the inference node's service and the root updater resolve the same address
// out of the same file: the second one must never hold a looser rule that
// lets what the machine's root downloads go somewhere the operator did not
// name. The caller decides where the value comes from (the process
// environment, the configuration file, or both).
func ResolveSoftwareReleaseURL(getenv func(string) string) (string, error) {
	baseURL := strings.TrimSpace(withEarlierNames(getenv)("SOFTWARE_RELEASE_URL"))
	if baseURL == "" || strings.TrimRight(baseURL, "/") == RetiredSoftwareReleaseURL {
		baseURL = DefaultSoftwareReleaseURL
	}
	if _, err := url.Parse(baseURL); err != nil || !strings.HasPrefix(baseURL, "http") {
		return baseURL, fmt.Errorf("SOFTWARE_RELEASE_URL must be an http(s) URL an inference node can download its software updates from (got %q); point it at the license server or a mirror and run %s", baseURL, operatormessage.ConfigApplyCommand)
	}
	return baseURL, nil
}

// ResolveOutboundProxy is the forward proxy one configuration names, the
// whole of the setting's rule, so the inference node's service and the root
// updater read it the same way out of the same file. It takes HTTPS_PROXY,
// HTTP_PROXY, NO_PROXY and ALL_PROXY, each in upper and lower case. Two
// spellings of one variable with different values are a configuration error
// naming both. ALL_PROXY is the address HTTPS_PROXY leaves unset, as curl
// reads it; the node's connections are all HTTPS, so HTTP_PROXY is checked
// but never used. A SOCKS address in any of them is refused.
func ResolveOutboundProxy(getenv func(string) string) (*outboundproxy.Proxy, error) {
	return ResolveOutboundProxyFrom(outboundproxy.ConfigurationFile, getenv)
}

// ResolveOutboundProxyFrom is ResolveOutboundProxy over the variables of
// source: the configuration file, or the shell of a first install.
func ResolveOutboundProxyFrom(source outboundproxy.Source, getenv func(string) string) (*outboundproxy.Proxy, error) {
	values, err := proxyVariableValues(source, getenv)
	if err != nil {
		return nil, err
	}
	if values["HTTP_PROXY"] != "" {
		if _, err := outboundproxy.ParseSetting(source, "HTTP_PROXY", values["HTTP_PROXY"]); err != nil {
			return nil, err
		}
	}
	httpsName, httpsAddress := "HTTPS_PROXY", values["HTTPS_PROXY"]
	if httpsAddress == "" {
		httpsName, httpsAddress = "ALL_PROXY", values["ALL_PROXY"]
	} else if values["ALL_PROXY"] != "" {
		// Validated even though HTTPS_PROXY wins: a SOCKS address left in the
		// file is refused now, not when the other line is removed.
		if _, err := outboundproxy.ParseSetting(source, "ALL_PROXY", values["ALL_PROXY"]); err != nil {
			return nil, err
		}
	}
	proxy, err := outboundproxy.NewNamed(source, httpsName, httpsAddress, values["NO_PROXY"])
	if err != nil {
		return nil, err
	}
	return proxy.WithVariables(values).TrustingRoots(machineroots.Machine().Pool), nil
}

// proxyVariables are the proxy variables the node reads; each also has its
// lower-case spelling.
var proxyVariables = []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "ALL_PROXY"}

// isProxyVariable says whether name is one of the proxy variables, in either
// spelling.
func isProxyVariable(name string) bool {
	return slices.Contains(proxyVariables, strings.ToUpper(name))
}

// proxyVariableValues are the proxy variables source sets, by their upper-case
// name; one that is not set is absent. Two spellings of one variable may name
// the same proxy or the same destinations in different words; two different
// ones are refused.
func proxyVariableValues(source outboundproxy.Source, getenv func(string) string) (map[string]string, error) {
	values := map[string]string{}
	for _, variable := range proxyVariables {
		value, err := proxyVariableValue(source, getenv, variable)
		if err != nil {
			return nil, err
		}
		if value != "" {
			values[variable] = value
		}
	}
	return values, nil
}

// proxyVariableValue is the value of one proxy variable across its two
// spellings: the one that is set, or the shared value when both are set
// alike. Two different values are refused, naming both spellings.
func proxyVariableValue(source outboundproxy.Source, getenv func(string) string, variable string) (string, error) {
	lower := strings.ToLower(variable)
	upperValue, lowerValue := strings.TrimSpace(getenv(variable)), strings.TrimSpace(getenv(lower))
	same := outboundproxy.SameAddress
	if variable == "NO_PROXY" {
		same = outboundproxy.SameExceptions
	}
	if upperValue != "" && lowerValue != "" && !same(upperValue, lowerValue) {
		where := "in this inference node's configuration"
		fix := fmt.Sprintf("  1. Keep one of them in %s and delete the other, or give both the same value.\n"+
			"  2. Apply it: %s", LinuxConfigFile, operatormessage.ConfigApplyCommand)
		if source == outboundproxy.Shell {
			where = "in your shell"
			fix = fmt.Sprintf("  1. Remove one of them: unset %s\n  2. Run the command again.", lower)
		}
		return "", fmt.Errorf(
			"%[1]s and %[2]s are both set %[5]s, with different values.\n"+
				"Cause: %[1]s is %[3]s and %[2]s is %[4]s; the node cannot tell which one you mean.\n"+
				"Fix:\n%[6]s",
			variable, lower, redactProxyValue(variable, upperValue), redactProxyValue(variable, lowerValue), where, fix)
	}
	if upperValue != "" {
		return upperValue, nil
	}
	return lowerValue, nil
}

// redactProxyValue hides a proxy address's credentials; NO_PROXY holds no
// secret and is shown as written.
func redactProxyValue(variable, value string) string {
	if variable == "NO_PROXY" {
		return value
	}
	return outboundproxy.RedactSetting(value)
}

// NewOutboundProxy is the forward proxy of two settings another process of
// this node resolved (outboundproxy.New), trusting this machine's roots in
// every HTTP transport it configures: the system roots plus the trusted
// certificate authorities folder, read once per process
// (machineroots.Machine).
func NewOutboundProxy(source outboundproxy.Source, httpsProxy, noProxy string) (*outboundproxy.Proxy, error) {
	proxy, err := outboundproxy.New(source, httpsProxy, noProxy)
	if err != nil {
		return nil, err
	}
	return proxy.TrustingRoots(machineroots.Machine().Pool), nil
}

// renderPermittedExecutionClassOverrides renders the permitted set in sorted
// order, so the refusal names the exact set.
func renderPermittedExecutionClassOverrides() string {
	quoted := make([]string, len(permittedExecutionClassOverrides))
	for index, value := range permittedExecutionClassOverrides {
		quoted[index] = "'" + value + "'"
	}
	return "[" + strings.Join(quoted, ", ") + "]"
}

// pinnedImageReferencePattern accepts a reference with a tag and a sha256
// digest, so verification never runs an unpinned image.
var pinnedImageReferencePattern = regexp.MustCompile(`^.+:[^/@]+@sha256:[0-9a-f]{64}$`)

// parseDottedVersion parses dot-separated integers; anything else is not a
// Docker API version this platform can interpret.
func parseDottedVersion(value string) ([]int, bool) {
	parts := strings.Split(value, ".")
	if len(parts) == 0 {
		return nil, false
	}
	parsed := make([]int, 0, len(parts))
	for _, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil {
			return nil, false
		}
		parsed = append(parsed, number)
	}
	return parsed, true
}

// SystemServiceDataDirectory is the data directory of an inference node
// installed as a system service on goos: the one the installer writes into
// the configuration file, and the default a root process falls back to
// when no configuration names one. One definition, so the installed node
// and an operator's root command line can never resolve two directories.
// Empty for an operating system the installer does not support.
func SystemServiceDataDirectory(goos string) string {
	switch goos {
	case "linux":
		return "/var/lib/onprem-ai/inference-node"
	case "darwin":
		return "/Library/Application Support/onprem.ai/state/inference-node"
	default:
		return ""
	}
}

// SystemServiceCacheDirectory is the cache directory of an inference node
// installed as a system service on goos: the one the installer writes into
// the configuration file (and, on Linux, the service manager creates for the
// service account), and the default a root process falls back to. Empty for
// an operating system the installer does not support.
func SystemServiceCacheDirectory(goos string) string {
	switch goos {
	case "linux":
		return "/var/cache/onprem-ai/inference-node"
	case "darwin":
		return "/Library/Caches/onprem.ai/inference-node"
	default:
		return ""
	}
}

// SystemMachineIdentityFilePath is where the root-run machine identity
// helper writes its facts on goos: a runtime directory root owns and the
// service account's group may read, rewritten at every boot. Empty where no
// helper is installed.
func SystemMachineIdentityFilePath(goos string) string {
	if goos == "linux" {
		return "/run/onprem-ai/machine-identity.json"
	}
	return ""
}

// CrashKernelLogUnit is the root-run oneshot unit that copies the newest
// kdump kernel log (a root-only file under /var/crash) for the inference node
// before every start of the node.
const CrashKernelLogUnit = "onprem-ai-crash-kernel-log.service"

// KdumpCrashDirectory is where kdump writes one directory per crash, its
// files root's with mode 0600: the crash kernel log unit lists it, and the
// node only names it.
const KdumpCrashDirectory = "/var/crash"

// CrashKernelLogTailBytes is how much of the end of the newest kdump file
// the crash kernel log unit copies and the node reads: the panic ends the
// file, and the out-of-memory dump is just before it.
const CrashKernelLogTailBytes = 4 << 20

// SystemCrashKernelLogFilePath is where that unit puts its copy on goos: the
// end of the newest kdump kernel log, with the modification time of the file
// it was copied from, in the runtime directory root owns and the service
// account's group may read. Empty where no such unit is installed.
func SystemCrashKernelLogFilePath(goos string) string {
	if goos == "linux" {
		return "/run/onprem-ai/crash-kernel-log.txt"
	}
	return ""
}

// SystemCrashKernelLogResultFilePath is that unit's answer on goos, written
// last at every run: "copied <path of the kdump file>", or "none" when no
// kdump file exists. A missing answer means the unit did not complete since
// the machine started. Empty where no such unit is installed.
func SystemCrashKernelLogResultFilePath(goos string) string {
	if goos == "linux" {
		return "/run/onprem-ai/crash-kernel-log-result.txt"
	}
	return ""
}

// defaultCacheDirectory is the system service's cache directory for a root
// process, the operating system's cache place for an unprivileged one.
func defaultCacheDirectory() string {
	if os.Geteuid() == 0 {
		if directory := SystemServiceCacheDirectory(runtime.GOOS); directory != "" {
			return directory
		}
	}
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "onprem-ai", "platform", "inference-node")
}

// defaultDataDirectory is the system service's directory for a root
// process, the operating system's application-data place for an
// unprivileged one.
func defaultDataDirectory() string {
	if os.Geteuid() == 0 {
		if directory := SystemServiceDataDirectory(runtime.GOOS); directory != "" {
			return directory
		}
	}
	var base string
	switch runtime.GOOS {
	case "windows":
		if appData := os.Getenv("LOCALAPPDATA"); appData != "" {
			base = appData
		}
	case "darwin":
		if home, err := os.UserHomeDir(); err == nil {
			base = filepath.Join(home, "Library", "Application Support")
		}
	default:
		if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
			base = xdg
		} else if home, err := os.UserHomeDir(); err == nil {
			base = filepath.Join(home, ".local", "share")
		}
	}
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "onprem-ai", "platform", "inference-node")
}

func positiveFloatSetting(getenv func(string) string, name string, fallback float64) (float64, error) {
	text := strings.TrimSpace(getenv(name))
	if text == "" {
		return fallback, nil
	}
	value, err := strconv.ParseFloat(text, 64)
	if err != nil || value <= 0 {
		return fallback, fmt.Errorf("%s=%q must be a number greater than 0", name, text)
	}
	return value, nil
}

// The default and the floor of ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND:
// a package of a few MB takes seconds at the default, and the floor keeps one
// from taking hours.
const (
	defaultErrorReportPackageUploadBytesPerSecond int64 = 2_000_000
	minimumErrorReportPackageUploadBytesPerSecond int64 = 100_000
)

func atLeastInt64Setting(getenv func(string) string, name string, fallback, minimum int64) (int64, error) {
	text := strings.TrimSpace(getenv(name))
	if text == "" {
		return fallback, nil
	}
	value, err := strconv.ParseInt(text, 10, 64)
	if err != nil || value < minimum {
		return fallback, fmt.Errorf("%s=%q must be an integer of at least %d", name, text, minimum)
	}
	return value, nil
}

func atLeastOneIntSetting(getenv func(string) string, name string, fallback int) (int, error) {
	text := strings.TrimSpace(getenv(name))
	if text == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(text)
	if err != nil || value < 1 {
		return fallback, fmt.Errorf("%s=%q must be an integer of at least 1", name, text)
	}
	return value, nil
}

func hostnameOrDefault() string {
	hostname, err := os.Hostname()
	if err != nil || hostname == "" {
		return "unknown-host"
	}
	return hostname
}
