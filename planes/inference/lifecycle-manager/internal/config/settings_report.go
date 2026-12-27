package config

import (
	"fmt"
	"maps"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// fileSetting is one setting of the configuration file.
type fileSetting struct {
	name string
	// value is the setting as the inference node runs with it, its default
	// included; empty when it is not set and has no default.
	value func(Settings) string
	// platformOwned settings are written by the install, or used only in
	// development and tests: config show lists one when the file or the service
	// sets it.
	platformOwned bool
}

// fileSettings are every setting the inference node reads, in the order the
// config commands show them. TestFileSettingsAreEverySettingTheNodeReads holds
// the list to what Load asks for.
var fileSettings = []fileSetting{
	{name: "CONTROL_PLANE_ADDRESSES", value: func(s Settings) string { return strings.Join(s.ControlPlaneAddresses, ",") }},
	{name: "HTTPS_PROXY", value: proxyVariable("HTTPS_PROXY")},
	{name: "HTTP_PROXY", value: proxyVariable("HTTP_PROXY")},
	{name: "NO_PROXY", value: proxyVariable("NO_PROXY")},
	{name: "ALL_PROXY", value: proxyVariable("ALL_PROXY")},
	{name: "SOFTWARE_RELEASE_URL", value: func(s Settings) string { return s.SoftwareReleaseURL }},
	{name: "INFERENCE_NODE_DISPLAY_NAME", value: func(s Settings) string { return s.InferenceNodeDisplayName }},
	{name: "INFERENCE_NODE_HARDWARE_DISPLAY_NAME", value: func(s Settings) string { return s.HardwareDisplayName }},
	{name: "INFERENCE_NODE_DATA_DIRECTORY", value: func(s Settings) string { return s.InferenceNodeDataDirectory }},
	{name: "INFERENCE_NODE_DATABASE_PATH", value: func(s Settings) string { return s.InferenceNodeDatabasePath }},
	{name: "INFERENCE_NODE_CACHE_DIRECTORY", value: func(s Settings) string { return s.InferenceNodeCacheDirectory }},
	{name: "CONTAINER_ENGINE", value: func(s Settings) string {
		engine, _ := ResolveContainerEngine(s.Getenv)
		return string(engine)
	}},
	{name: "EXECUTION_CLASS", value: func(s Settings) string { return s.ExecutionClassOverride }},
	{name: "MODEL_WEIGHTS_MAX_CONCURRENT_DOWNLOADS", value: func(s Settings) string { return strconv.Itoa(s.ModelWeightsMaxConcurrentDownloads) }},
	{name: "ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND", value: func(s Settings) string {
		return strconv.FormatInt(s.ErrorReportPackageUploadBytesPerSecond, 10)
	}},
	{name: "RECONNECT_INITIAL_SECONDS", value: func(s Settings) string { return seconds(s.ReconnectInitialSeconds) }},
	{name: "RECONNECT_MAX_SECONDS", value: func(s Settings) string { return seconds(s.ReconnectMaxSeconds) }},
	{name: "SAME_ENDPOINT_RETRY_COUNT", value: func(s Settings) string { return strconv.Itoa(s.SameEndpointRetryCount) }},
	{name: "TELEMETRY_INTERVAL_SECONDS", value: func(s Settings) string { return seconds(s.TelemetryIntervalSeconds) }},
	{name: "TRANSFER_PROGRESS_INTERVAL_SECONDS", value: func(s Settings) string { return seconds(s.TransferProgressIntervalSeconds) }},
	{name: "MODEL_STORAGE_REQUEST_TIMEOUT_SECONDS", value: func(s Settings) string { return seconds(s.ModelStorageRequestTimeoutSeconds) }},
	{name: "MODEL_STORAGE_HTTP_TIMEOUT_SECONDS", value: func(s Settings) string { return seconds(s.ModelStorageHTTPTimeoutSeconds) }},
	{name: "DOCKER_API_MINIMUM_VERSION", value: func(s Settings) string { return s.DockerAPIMinimumVersion }},
	{name: "DOCKER_PROBE_TIMEOUT_SECONDS", value: func(s Settings) string { return seconds(s.DockerProbeTimeoutSeconds) }},
	{name: "DOCKER_VERIFICATION_IMAGE", value: func(s Settings) string { return s.DockerVerificationImage }},
	{name: "DCGM_EXPORTER_IMAGE", value: func(s Settings) string { return s.DcgmExporterImage }},
	{name: "DCGM_SCRAPE_INTERVAL_SECONDS", value: func(s Settings) string { return seconds(s.DcgmScrapeIntervalSeconds) }},
	{name: "DCGM_SCRAPE_TIMEOUT_SECONDS", value: func(s Settings) string { return seconds(s.DcgmScrapeTimeoutSeconds) }},
	{name: "INFERENCE_NODE_ID", platformOwned: true, value: func(s Settings) string { return s.ConfiguredInferenceNodeID }},
	{name: "CONTAINER_ADMISSION_CONTROL_SOCKET_PATH", platformOwned: true, value: asWritten("CONTAINER_ADMISSION_CONTROL_SOCKET_PATH")},
	{name: "DOCKER_API_SOCKET_PATH", platformOwned: true, value: asWritten("DOCKER_API_SOCKET_PATH")},
	{name: "DOCKER_HOST", platformOwned: true, value: asWritten("DOCKER_HOST")},
	{name: "MACHINE_IDENTITY_FILE", platformOwned: true, value: func(s Settings) string { return s.MachineIdentityFilePath }},
	{name: "VMAGENT_EXECUTABLE", platformOwned: true, value: func(s Settings) string { return s.VmagentExecutablePath }},
	{name: "LIFECYCLE_MANAGER_INSTALL_ROOT", platformOwned: true, value: func(s Settings) string { return s.LifecycleManagerInstallRoot }},
	{name: "INFERENCE_NODE_DEVELOPMENT_CHECKOUT", platformOwned: true, value: asWritten("INFERENCE_NODE_DEVELOPMENT_CHECKOUT")},
	{name: "APP_VERSION", platformOwned: true, value: asWritten("APP_VERSION")},
	{name: "BOOT_ID", platformOwned: true, value: asWritten("BOOT_ID")},
}

func asWritten(name string) func(Settings) string {
	return func(s Settings) string { return strings.TrimSpace(s.Getenv(name)) }
}

func proxyVariable(name string) func(Settings) string {
	return func(s Settings) string { return s.OutboundProxy.Variables()[name] }
}

func seconds(value float64) string { return strconv.FormatFloat(value, 'f', -1, 64) }

// isFileSetting says whether the inference node reads name from its
// configuration file. The proxy variables are read in both spellings.
func isFileSetting(name string) bool {
	if isProxyVariable(name) {
		return true
	}
	for _, setting := range fileSettings {
		if setting.name == name {
			return true
		}
	}
	return false
}

// Where a setting's value in effect comes from.
const (
	// SettingFromConfigFile: a line of the configuration file.
	SettingFromConfigFile = "config-file"
	// SettingFromDefault: no line names it.
	SettingFromDefault = "default"
	// SettingFromBefore: the service started with it, and the configuration
	// file does not give this value now.
	SettingFromBefore = "set-before"
)

// SettingInEffect is one setting as the inference node runs with it. Values are
// shown with a sign-in in an address removed.
type SettingInEffect struct {
	Name string `json:"name"`
	// Value is the value in effect; nil when none is set and the setting has no
	// default. While the inference node does not run, it is the value of the
	// next start.
	Value *string `json:"value"`
	// Source is where the value comes from.
	Source string `json:"source"`
	// NotApplied says that the configuration file gives another value than the
	// one in effect: an edit that waits for onprem-ai-node config apply, or for
	// the next start. ValueAfterApply is the value then.
	NotApplied      bool    `json:"edit_not_applied"`
	ValueAfterApply *string `json:"value_after_config_apply"`
}

// SettingsReport is what onprem-ai-node config show and config check answer.
type SettingsReport struct {
	ConfigFile string `json:"config_file"`
	// ConfigFileExists is false on a machine without an installed inference node.
	ConfigFileExists bool `json:"config_file_exists"`
	// InferenceNodeRunning is false while the service is stopped: its next start
	// takes the configuration file as it is then.
	InferenceNodeRunning bool `json:"inference_node_running"`
	// Mistakes are why the configuration file cannot be applied.
	Mistakes []string `json:"mistakes"`
	// SkippedLines are the lines that set nothing the inference node reads.
	SkippedLines []string `json:"skipped_lines"`
	// RenamedLines name each line with a setting's earlier name, which works.
	RenamedLines []string          `json:"renamed_lines"`
	Settings     []SettingInEffect `json:"settings"`
}

// NotApplied are the settings whose value in the configuration file is not in
// effect.
func (r SettingsReport) NotApplied() []SettingInEffect {
	var waiting []SettingInEffect
	for _, setting := range r.Settings {
		if setting.NotApplied {
			waiting = append(waiting, setting)
		}
	}
	return waiting
}

// NewSettingsReport compares the settings the service runs with, which are the
// variables of its process (nil while it does not run), with the ones its next
// start would take from the configuration file. older is the older
// configuration file, which the service manager reads too when it exists: a
// setting only that file has counts. installedFor is the container engine the
// inference node was installed for, empty when that is not known.
func NewSettingsReport(file, older ConfigurationFile, running map[string]string, installedFor ContainerEngine) SettingsReport {
	next := file
	next.Values = maps.Clone(older.Values)
	if next.Values == nil {
		next.Values = map[string]string{}
	}
	maps.Copy(next.Values, file.Values)
	report := SettingsReport{ConfigFile: file.Path, ConfigFileExists: file.Exists, Mistakes: []string{},
		SkippedLines: file.Skipped, RenamedLines: file.Renamed}
	report.Mistakes = append(report.Mistakes, next.notUsable()...)

	defaults := settingValues(nil)
	after := settingValues(next.Values)
	inEffect := settingValues(running)
	if installed := string(installedFor); installed != "" && after != nil && installed != after["CONTAINER_ENGINE"] {
		report.Mistakes = append(report.Mistakes, next.withLine(fmt.Sprintf("CONTAINER_ENGINE is %[1]s now, and this inference node was "+
			"installed for %[2]s: its services, containers and images belong to %[2]s. Write CONTAINER_ENGINE=%[2]s again. To use %[1]s, "+
			"uninstall the inference node (sudo onprem-ai-node uninstall) and install it again", after["CONTAINER_ENGINE"], installed)))
	}
	if running == nil || inEffect == nil {
		// Not running, or a process that is about to end because it refuses its
		// settings: the file is all there is to show.
		inEffect = after
	} else {
		report.InferenceNodeRunning = true
	}
	for _, setting := range fileSettings {
		value, shown := inEffect[setting.name]
		if !shown {
			// A mistake in the file and no running service: the file's text.
			if value = next.Values[setting.name]; value == "" {
				value = defaults[setting.name]
			}
		}
		_, inFile := next.Values[setting.name]
		if setting.platformOwned && !inFile && value == defaults[setting.name] {
			continue
		}
		entry := SettingInEffect{Name: setting.name, Value: shownValue(setting.name, value)}
		fileValue, comparable := after[setting.name]
		same := fileValue == value
		if !comparable {
			// The file has a mistake: no edit waits, and its text is compared.
			same = sameSettingValue(setting.name, next.Values[setting.name], value)
		}
		switch {
		case next.sets(setting.name) && same:
			entry.Source = SettingFromConfigFile
		case value == defaults[setting.name]:
			entry.Source = SettingFromDefault
		default:
			entry.Source = SettingFromBefore
		}
		if comparable && !same {
			entry.NotApplied, entry.ValueAfterApply = true, shownValue(setting.name, fileValue)
		}
		report.Settings = append(report.Settings, entry)
	}
	return report
}

// sets says whether the file names a value for the setting, in either spelling
// of a proxy variable.
func (f ConfigurationFile) sets(name string) bool {
	if strings.TrimSpace(f.Values[name]) != "" {
		return true
	}
	return isProxyVariable(name) && strings.TrimSpace(f.Values[strings.ToLower(name)]) != ""
}

// settingValues are the values of every setting under one set of variables, as
// the inference node would run with them; nil when it refuses them.
func settingValues(variables map[string]string) map[string]string {
	settings, err := Load(func(name string) string { return variables[name] })
	if err != nil {
		return nil
	}
	values := make(map[string]string, len(fileSettings))
	for _, setting := range fileSettings {
		values[setting.name] = setting.value(settings)
	}
	return values
}

// shownValue is a value as an operator sees it: without a sign-in, and nil when
// there is none.
func shownValue(name, value string) *string {
	if value == "" {
		return nil
	}
	if isProxyVariable(name) && name != "NO_PROXY" || strings.Contains(value, "://") {
		value = outboundproxy.RedactSetting(value)
	}
	return &value
}
