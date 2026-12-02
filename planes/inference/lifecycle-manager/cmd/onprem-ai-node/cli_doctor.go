// The operator-facing `onprem-ai-node doctor` command. This is the diagnostics
// exception the operator-surface rule values — how an operator inspects a
// node that cannot reach the control plane at all — and it shares every
// implementation it touches: the same hardware registry, the same Docker
// runtime probe, and the same containers.VerifyDockerContainers the node's
// own startup uses, never a second copy.
//
// The output is the operator-message rendering first (the verdict, every
// expected condition with its next step, the one defect class flagged as a
// defect) and the complete JSON report after it — the report's field names
// are exactly the shapes the debug guides document, because the debug
// guides send operators to those fields.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
)

// doctorLocalStateNote is printed to standard error, the landed commands'
// note pattern: what this command does and does not change. The doctor
// observes (and initializes this node's database for the identity
// resolution — a command that observes state may be the first process ever
// to read this database file); --verify-containers additionally runs one
// throwaway container and removes it.
const doctorLocalStateNote = "Checking this inference node's hardware, Docker, and configuration. " +
	"This command changes nothing on the node; --verify-containers additionally runs one " +
	"throwaway container with the GPUs attached and removes it afterwards (pulling its small image when Docker does not hold it)."

// doctorUsage is the doctor's usage and help text.
const doctorUsage = "Usage: onprem-ai-node doctor [--verify-containers] [--json]\n" +
	"  Checks this inference node's hardware, Docker, configuration and connection to the control plane, and\n" +
	"  says whether it works as configured. It changes nothing on the node and works without the control plane.\n" +
	"  Exit status 0: working as configured; 1: not."

// runDoctorCommand dispatches `onprem-ai-node doctor [--verify-containers] [--json]`.
// It runs under runCLICommand like every command:
// a failure that escapes becomes one error report, and the exit code and the
// message an operator sees are unchanged apart from the id added to them.
func runDoctorCommand(settings config.Settings, args []string) int {
	flags := flag.NewFlagSet("onprem-ai-node doctor", flag.ContinueOnError)
	flags.Usage = func() {
		_, _ = fmt.Fprintln(flags.Output(), doctorUsage)
		flags.PrintDefaults()
	}
	verifyContainers := flags.Bool("verify-containers", false,
		"also start one throwaway container with the GPUs attached, check that the GPUs are visible inside it, "+
			"and remove it. It pulls the small pinned verification image (DOCKER_VERIFICATION_IMAGE, busybox by default) "+
			"when Docker does not hold it yet")
	asJSON := flags.Bool("json", false, "print the complete report as one JSON document on standard output, and no other text")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		if err == nil {
			_, _ = fmt.Fprintln(os.Stderr, doctorUsage)
		}
		return 2
	}
	return runCLICommand("onprem-ai-node doctor", func() (int, error) {
		return doctor(settings, *verifyContainers, *asJSON)
	})
}

// doctor runs the check and prints its outcome: the note on standard error,
// then the operator-message verdict on standard output, or with --json the
// JSON report alone. A degraded node is this command's ANSWER, not its
// failure — the exit code carries it (0 ok, 1 degraded), and no error report
// is written for it.
func doctor(settings config.Settings, verifyContainers, asJSON bool) (int, error) {
	report, healthy, err := buildDoctorReport(context.Background(), settings, verifyContainers)
	if err != nil {
		return 1, err
	}
	fmt.Fprintln(os.Stderr, doctorLocalStateNote)
	if asJSON {
		err = printJSONTo(os.Stdout, report)
	} else {
		err = printDoctorReport(os.Stdout, report, settings.ExecutionClassOverride)
	}
	if err != nil {
		return 1, err
	}
	if healthy {
		return 0, nil
	}
	return 1, nil
}

// buildDoctorReport assembles the report and the verdict: the hardware
// report, the optional full verification, and the healthy computation.
func buildDoctorReport(
	ctx context.Context, settings config.Settings, verifyContainers bool,
) (doctorReport, bool, error) {
	// The doctor opens this node's own state store and initializes it: the
	// identity resolver the registry needs lives there, and a command that
	// observes state may be the first process ever to read this database
	// file. The error-reports commands stay read-only instead; this one
	// deliberately does not.
	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		return doctorReport{}, false, err
	}
	defer func() { _ = store.Close() }()
	if _, err := store.Initialize(
		ctx, settings.ConfiguredInferenceNodeID, settings.BootstrapControlPlaneAddresses); err != nil {
		return doctorReport{}, false, err
	}

	// The providers, observed at the seam the registry itself probes through.
	// The registry keeps its detections private, so each provider is wrapped
	// to record the detection the registry ran — one detection per provider,
	// the same outcomes discovery used, never a second probe run. The
	// provider list is the full picture: every provider this platform can
	// host reports its detection, and every provider it cannot hosts a
	// not-applicable row with the platform reason, so the listing answers
	// "why don't I see Apple Metal on Linux?" in the same rows as
	// everything else.
	_, providers := hardwareProviders(settings)
	observed := make([]*observingProvider, len(providers))
	wrapped := make([]hardware.Provider, len(providers))
	for index, provider := range providers {
		observed[index] = &observingProvider{inner: provider}
		wrapped[index] = observed[index]
	}
	registry := hardware.NewRegistry(store.ResolveComputeDeviceIdentities, slog.Default(), wrapped...)
	devices, err := registry.Initialize(ctx)
	if err != nil {
		return doctorReport{}, false, err
	}
	if err := registry.Close(ctx); err != nil {
		return doctorReport{}, false, err
	}
	detections := registry.Detections()

	// The inventory — the same collector the node's own snapshot uses, so
	// the doctor's count and the control plane's inventory agree.
	var hardwareDisplayName *string
	if settings.HardwareDisplayName != "" {
		hardwareDisplayName = &settings.HardwareDisplayName
	}
	inventory := hardware.CollectNodeHardwareInventory(devices, hardwareDisplayName, settings.MachineIdentityFilePath)

	// The Docker runtime probe — the same probe, socket resolution, and
	// timeout the node's own startup uses (runNode's wiring): the verdict
	// here can never disagree with the class the node registers.
	dockerProbeTimeout := time.Duration(settings.DockerProbeTimeoutSeconds * float64(time.Second))
	dockerProbe := containers.Probe(
		func(socketPath string) (containers.DockerClient, error) {
			return containers.Dial(socketPath, dockerProbeTimeout)
		},
		devices,
		containers.ProbeSettings{
			Getenv:                  settings.Getenv,
			DockerAPIMinimumVersion: settings.DockerAPIMinimumVersion,
		},
	)

	observedAt := time.Now()
	platform := hardware.CurrentPlatform()
	report := doctorReport{
		Version:               settings.Version,
		ControlPlaneAddresses: settings.BootstrapControlPlaneAddresses,
		DatabasePath:          settings.InferenceNodeDatabasePath,
		ComputeDeviceCount:    len(inventory.ComputeDevices),
		Platform:              platform.DisplayName(),
		Architecture:          runtime.GOARCH,
		Providers:             make([]doctorProviderRow, 0, len(detections)),
	}
	for _, detection := range detections {
		report.Providers = append(report.Providers, doctorProviderRowOf(detection))
	}
	// The engine presence detections — the same DetectEngines the node's own
	// startup runs and reports in NodeHello, over the same adapters, so the
	// doctor's live listing and the panel can never disagree about which
	// engines are installed.
	report.Engines = make([]doctorEngineRow, 0)
	for _, detection := range engines.DetectEngines(ctx) {
		report.Engines = append(report.Engines, doctorEngineRowOf(detection))
	}
	report.DeclaredExecutionClass = containers.DeclaredExecutionClass(&dockerProbe, settings.ExecutionClassOverride)
	report.DockerRuntimeProbeResult = doctorProbeResultRowOf(dockerProbe, observedAt)

	var verification *containers.VerificationResult
	if verifyContainers {
		result := runDoctorVerification(ctx, settings, devices, dockerProbe)
		verification = &result
		verificationRow := doctorVerificationRowOf(result, observedAt)
		report.DockerContainerVerificationResult = &verificationRow
	}

	report.Membership = doctorMembershipOf(ctx, settings)
	// The model weights label (L6): the install recorded the persistent rule
	// as root, but the control-plane move of the weights directory runs as
	// the service account and cannot carry the label over, so a directory
	// the containers cannot read is this command's to name, with the root
	// commands that fix it.
	report.CachedFileSetDirectoryLabel = doctorCachedFileSetDirectoryLabel(ctx, store, settings, dockerProbeTimeout)
	report.Proxy = doctorProxyOf(ctx, settings)
	report.TrustedCertificateAuthorities = doctorTrustedAuthorities(settings)
	report.SettingsFiles = doctorConfigFilesOf(runtime.GOOS, "")
	if runtime.GOOS == "linux" {
		row := doctorPanicOnOutOfMemoryOf("/")
		report.PanicOnOutOfMemory = &row
	}

	healthy := doctorVerdict(report.Providers, settings.ExecutionClassOverride, dockerProbe, verification) &&
		report.Membership.Problem == nil &&
		report.CachedFileSetDirectoryLabel.State != doctorLabelMissing
	if healthy {
		report.Status = doctorStatusOK
	} else {
		report.Status = doctorStatusDegraded
	}
	return report, healthy, nil
}

// doctorVerdict answers "is this node working as configured?", not "is this
// node maximally capable?": being direct-process is never a fault on its own,
// whatever the reason — without a pin the operator has expressed no
// requirement for container execution — while a pinned container class is
// enforced, and a probe that broke is always actionable because it decided
// nothing.
func doctorVerdict(
	providers []doctorProviderRow,
	executionClassOverride string,
	dockerProbe containers.ProbeResult,
	verification *containers.VerificationResult,
) bool {
	usableProviderCount := 0
	for _, provider := range providers {
		if provider.Usable {
			usableProviderCount++
		}
	}
	dockerRuntimeNeedsAttention :=
		dockerProbe.NodeStatus == containers.NodeStatusFailed ||
			(executionClassOverride == containers.ExecutionClassContainer &&
				dockerProbe.NodeStatus != containers.NodeStatusAvailable)
	return usableProviderCount > 0 && !dockerRuntimeNeedsAttention &&
		(verification == nil || verification.Succeeded)
}

// runDoctorVerification runs the landed full verification against the real
// host: the same
// containers.VerifyDockerContainers the node's startup path would run, over
// the client the Go signature makes the caller own — dialed on the same
// socket resolution the probe used, with the probe timeout. On a light-probe
// failure the shared implementation short-circuits itself (a nil client is
// never touched on that path), so the skip semantics also have exactly one
// implementation. A dial failure becomes the first check FAILED with the
// complete redacted reason and the rest skipped.
func runDoctorVerification(
	ctx context.Context,
	settings config.Settings,
	devices []domain.ComputeDevice,
	lightProbe containers.ProbeResult,
) containers.VerificationResult {
	if lightProbe.NodeStatus != containers.NodeStatusAvailable {
		return containers.VerifyDockerContainers(
			ctx, nil, settings.ConfiguredInferenceNodeID, devices, lightProbe,
			settings.DockerVerificationImage, settings.DockerProbeTimeoutSeconds)
	}
	socketPath := containers.ResolveSocket(settings.Getenv)
	timeout := time.Duration(settings.DockerProbeTimeoutSeconds * float64(time.Second))
	client, dialErr := containers.Dial(socketPath, timeout)
	if dialErr != nil {
		return doctorVerificationForDialFailure(dialErr)
	}
	defer client.Close()
	return containers.VerifyDockerContainers(
		ctx, client, settings.ConfiguredInferenceNodeID, devices, lightProbe,
		settings.DockerVerificationImage, settings.DockerProbeTimeoutSeconds)
}

// doctorVerificationForDialFailure is the result a dial failure produces
// when the client cannot be constructed: the first check FAILED with the
// complete redacted reason, the rest skipped,
// docker-verification-container-failed the reason.
func doctorVerificationForDialFailure(dialErr error) containers.VerificationResult {
	detail := redaction.RedactSensitiveDetailLine(dialErr.Error(), redaction.DefaultDetailLineLimit)
	checks := make([]containers.VerificationCheck, 0, len(containers.AllVerificationCheckNames))
	checks = append(checks, containers.VerificationCheck{
		Name:   containers.AllVerificationCheckNames[0],
		Result: containers.CheckStatusFailed,
		Detail: detail,
	})
	for _, name := range containers.AllVerificationCheckNames[1:] {
		checks = append(checks, containers.VerificationCheck{
			Name:   name,
			Result: containers.CheckStatusSkipped,
			Detail: "short-circuited by docker-verification-container-failed",
		})
	}
	return containers.VerificationResult{
		Succeeded:  false,
		ReasonCode: containers.ReasonVerificationContainerFailed,
		Message:    detail,
		Checks:     checks,
	}
}

// observingProvider records the detection the registry's own Initialize
// ran, so `onprem-ai-node doctor` reports the same detection outcomes the hardware
// loop used — the registry keeps its detections private, and this seam
// observes them without a second probe run.
type observingProvider struct {
	inner     hardware.Provider
	mu        sync.Mutex
	detection hardware.ProviderDetection
}

func (p *observingProvider) ProviderName() string { return p.inner.ProviderName() }

func (p *observingProvider) Probe(ctx context.Context) hardware.ProviderDetection {
	detection := p.inner.Probe(ctx)
	p.mu.Lock()
	p.detection = detection
	p.mu.Unlock()
	return detection
}

func (p *observingProvider) Discover(
	ctx context.Context, detection hardware.ProviderDetection,
) ([]domain.ComputeDeviceObservation, error) {
	return p.inner.Discover(ctx, detection)
}

func (p *observingProvider) Sample(
	ctx context.Context, detection hardware.ProviderDetection,
) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return p.inner.Sample(ctx, detection)
}

func (p *observingProvider) Close(ctx context.Context) error { return p.inner.Close(ctx) }

// detection_ is the recorded detection outcome. A chain the registry's own
// 5-second bound gave up on may never have returned when the doctor reads
// this — the registry's verdict for that provider is the timeout, so that
// is what an unrecorded probe reports, in the registry's own shape
// (hardware.TimedOutDetection); a late-arriving answer is more informative
// still and is reported as what it is.
func (p *observingProvider) recordedDetection() hardware.ProviderDetection {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.detection.ProviderName == "" {
		return hardware.TimedOutDetection(p.inner.ProviderName(), "exceeded 5 seconds")
	}
	return p.detection
}

// The report's statuses.
const (
	doctorStatusOK       = "ok"
	doctorStatusDegraded = "degraded"
)

// doctorCapabilityRow is one capability of one provider in the report: the
// capability vocabulary's own names and states, with the complete reason
// every non-available state carries.
type doctorCapabilityRow struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// doctorProviderRow is one provider's detection outcome in the report: the
// overall verdict, the backend and driver version it settled on, the
// devices it found (even when unusable), and every capability with its
// state and reason — the capability-based detection contract's shape, the
// fields an operator is sent to by the debug guides.
type doctorProviderRow struct {
	Provider string `json:"provider"`
	Overall  string `json:"overall"`
	Usable   bool   `json:"usable"`
	// NotApplicableReason is why a provider this platform cannot host
	// carries no hardware here; empty for every real verdict.
	NotApplicableReason string `json:"not_applicable_reason,omitempty"`
	AccessBackend       string `json:"access_backend,omitempty"`
	// The dependency-version record: what the gates read, the debugging pair
	// (a behavior and the stack it happened on).
	DependencyVersions []doctorDependencyVersionRow `json:"dependency_versions"`
	DeviceCount        int                          `json:"device_count"`
	Devices            []doctorDeviceRow            `json:"devices"`
	Capabilities       []doctorCapabilityRow        `json:"capabilities"`
	// What the chain ran and what came back — one row per probe, always, so
	// a verdict that looks wrong is inspected from the raw answer the node
	// read.
	ProbeEvidence []doctorProbeEvidenceRow `json:"probe_evidence"`
}

// doctorProbeEvidenceRow is one probe's record in the report: what the node
// ran, what came back, and the probe's own failure text when it failed.
type doctorProbeEvidenceRow struct {
	Probe  string `json:"probe"`
	Output string `json:"output"`
	Error  string `json:"error,omitempty"`
}

// doctorProbeEvidenceRowsOf maps the detection's probe evidence onto the
// report rows.
func doctorProbeEvidenceRowsOf(evidence []probeevidence.Evidence) []doctorProbeEvidenceRow {
	rows := make([]doctorProbeEvidenceRow, 0, len(evidence))
	for _, entry := range evidence {
		rows = append(rows, doctorProbeEvidenceRow{
			Probe:  entry.Probe,
			Output: entry.Output,
			Error:  entry.Error,
		})
	}
	return rows
}

// doctorDependencyVersionRow is one dependency's version in the report.
type doctorDependencyVersionRow struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// doctorDeviceRow is one device the detection found, even when unusable.
type doctorDeviceRow struct {
	DeviceIdentifier string `json:"device_identifier"`
	Vendor           string `json:"vendor"`
	ModelName        string `json:"model_name,omitempty"`
	PciIdentifier    string `json:"pci_identifier,omitempty"`
	// The GPU core count the platform stated; 0 is omitted.
	GpuCoreCount    uint32 `json:"gpu_core_count,omitempty"`
	Usability       string `json:"usability"`
	UsabilityDetail string `json:"usability_detail,omitempty"`
}

func doctorProviderRowOf(detection hardware.ProviderDetection) doctorProviderRow {
	row := doctorProviderRow{
		Provider:            detection.ProviderName,
		Overall:             string(detection.Overall),
		NotApplicableReason: detection.NotApplicableReason,
		Usable:              detection.Usable(),
		AccessBackend:       detection.AccessBackend,
		DependencyVersions:  make([]doctorDependencyVersionRow, 0, len(detection.DependencyVersions)),
		DeviceCount:         len(detection.Devices),
		Devices:             make([]doctorDeviceRow, 0, len(detection.Devices)),
		Capabilities:        make([]doctorCapabilityRow, 0, len(detection.Capabilities)),
	}
	for _, dependency := range detection.DependencyVersions {
		row.DependencyVersions = append(row.DependencyVersions, doctorDependencyVersionRow{
			Name:    dependency.Name,
			Version: dependency.Version,
		})
	}
	for _, device := range detection.Devices {
		row.Devices = append(row.Devices, doctorDeviceRow{
			DeviceIdentifier: device.DeviceIdentifier,
			Vendor:           device.Vendor,
			ModelName:        device.ModelName,
			PciIdentifier:    device.PciIdentifier,
			GpuCoreCount:     device.GpuCoreCount,
			Usability:        string(device.Usability),
			UsabilityDetail:  device.UsabilityDetail,
		})
	}
	for _, capability := range detection.Capabilities {
		row.Capabilities = append(row.Capabilities, doctorCapabilityRow{
			Name:   capability.Name,
			Status: string(capability.Status),
			Reason: capability.Reason,
		})
	}
	row.ProbeEvidence = doctorProbeEvidenceRowsOf(detection.ProbeEvidence)
	return row
}

// doctorCheckRow is one check's outcome in the report: name, result, detail,
// elapsed_milliseconds — the reason a check failed lives at the result
// level, not per check.
type doctorCheckRow struct {
	Name                string  `json:"name"`
	Result              string  `json:"result"`
	Detail              *string `json:"detail"`
	ElapsedMilliseconds int     `json:"elapsed_milliseconds"`
}

func doctorCheckRowOf(name, result, detail string, elapsedMilliseconds int) doctorCheckRow {
	row := doctorCheckRow{
		Name:                name,
		Result:              result,
		ElapsedMilliseconds: elapsedMilliseconds,
	}
	if detail != "" {
		row.Detail = &detail
	}
	return row
}

// doctorProbeResultRow is the Docker runtime probe's dump. The
// ProbeResult carries no timestamp; the doctor stamps the report's own
// observation time.
type doctorProbeResultRow struct {
	Status              string           `json:"status"`
	ExecutionClass      string           `json:"execution_class"`
	ReasonCode          *string          `json:"reason_code"`
	Message             *string          `json:"message"`
	Retryable           bool             `json:"retryable"`
	DockerAPIVersion    *string          `json:"docker_api_version"`
	DockerServerVersion *string          `json:"docker_server_version"`
	Checks              []doctorCheckRow `json:"checks"`
	ObservedAt          string           `json:"observed_at"`
}

func doctorProbeResultRowOf(probe containers.ProbeResult, observedAt time.Time) doctorProbeResultRow {
	row := doctorProbeResultRow{
		Status:         probe.NodeStatus,
		ExecutionClass: probe.ExecutionClass,
		Retryable:      probe.Retryable,
		Checks:         make([]doctorCheckRow, 0, len(probe.Trace)),
		ObservedAt:     timestampISOFormat(observedAt),
	}
	for _, check := range probe.Trace {
		row.Checks = append(row.Checks,
			doctorCheckRowOf(check.Name, check.Status, check.Message, check.ElapsedMilliseconds))
	}
	if probe.ReasonCode != "" {
		row.ReasonCode = &probe.ReasonCode
	}
	if probe.Message != "" {
		row.Message = &probe.Message
	}
	if probe.DockerAPIVersion != "" {
		row.DockerAPIVersion = &probe.DockerAPIVersion
	}
	if probe.DockerServerVersion != "" {
		row.DockerServerVersion = &probe.DockerServerVersion
	}
	return row
}

// doctorVerificationRow is the full verification's dump; retryable is
// always true.
type doctorVerificationRow struct {
	Succeeded              bool             `json:"succeeded"`
	ReasonCode             *string          `json:"reason_code"`
	Message                *string          `json:"message"`
	Retryable              bool             `json:"retryable"`
	Checks                 []doctorCheckRow `json:"checks"`
	ContainerRemoved       *bool            `json:"container_removed"`
	ContainerRemovalDetail *string          `json:"container_removal_detail"`
	ObservedAt             string           `json:"observed_at"`
}

func doctorVerificationRowOf(
	verification containers.VerificationResult, observedAt time.Time,
) doctorVerificationRow {
	row := doctorVerificationRow{
		Succeeded:  verification.Succeeded,
		Retryable:  true,
		Checks:     make([]doctorCheckRow, 0, len(verification.Checks)),
		ObservedAt: timestampISOFormat(observedAt),
	}
	for _, check := range verification.Checks {
		row.Checks = append(row.Checks,
			doctorCheckRowOf(check.Name, check.Result, check.Detail, check.ElapsedMilliseconds))
	}
	if verification.ReasonCode != "" {
		row.ReasonCode = &verification.ReasonCode
	}
	if verification.Message != "" {
		row.Message = &verification.Message
	}
	if verification.ContainerRemoved != nil {
		removed := *verification.ContainerRemoved
		row.ContainerRemoved = &removed
	}
	if verification.ContainerRemovalDetail != "" {
		row.ContainerRemovalDetail = &verification.ContainerRemovalDetail
	}
	return row
}

// doctorReport is the report `onprem-ai-node doctor` prints — the same field names
// and shapes the debug guides document, because the debug guides send
// operators to these fields. The verification result appears only when
// --verify-containers ran.
type doctorReport struct {
	Status                            string                 `json:"status"`
	Version                           string                 `json:"version"`
	ControlPlaneAddresses             []string               `json:"control_plane_addresses"`
	DatabasePath                      string                 `json:"database_path"`
	Platform                          string                 `json:"platform"`
	Architecture                      string                 `json:"architecture"`
	Providers                         []doctorProviderRow    `json:"providers"`
	Engines                           []doctorEngineRow      `json:"engines"`
	ComputeDeviceCount                int                    `json:"compute_device_count"`
	DeclaredExecutionClass            string                 `json:"declared_execution_class"`
	DockerRuntimeProbeResult          doctorProbeResultRow   `json:"docker_runtime_probe_result"`
	DockerContainerVerificationResult *doctorVerificationRow `json:"docker_container_verification_result,omitempty"`
	Membership                        doctorMembershipRow    `json:"membership"`
	// CachedFileSetDirectoryLabel is the cached file set directory's SELinux label check
	// (L6): the label an enforcing container runtime needs is recorded by the
	// install as root, and a directory moved through the control plane cannot
	// carry it over — this row names it.
	CachedFileSetDirectoryLabel doctorCachedFileSetDirectoryLabelRow `json:"model_weights_label"`
	Proxy                       doctorProxyRow                       `json:"proxy"`
	// TrustedCertificateAuthorities is what every outbound TLS connection
	// trusts beside the system roots, and the engine's certs.d files for the
	// image pulls.
	TrustedCertificateAuthorities doctorTrustedAuthoritiesRow `json:"trusted_certificate_authorities"`
	// SettingsFiles is where this node's config file is, and what an older
	// file beside it means.
	SettingsFiles doctorConfigFilesRow `json:"config_files"`
	// PanicOnOutOfMemory is whether the machine restarts instead of stopping
	// one process when it runs out of memory: a warning, never a degraded
	// verdict. Null where the machine has no such setting (macOS).
	PanicOnOutOfMemory *doctorPanicOnOutOfMemoryRow `json:"panic_on_oom"`
}

// doctorEngineRow is one engine's presence-check outcome in the report: the
// contract engine name, the verdict, the installed version (empty when the
// engine reports none), the complete reason for every verdict but detected,
// and what the node ran to find the engine and what came back — the fields
// the panel renders from the node's own report.
type doctorEngineRow struct {
	Engine  string `json:"engine"`
	Status  string `json:"status"`
	Version string `json:"version"`
	Reason  string `json:"reason"`
	// What the node ran to find this engine and what came back, always.
	ProbeEvidence []doctorProbeEvidenceRow `json:"probe_evidence"`
}

// doctorEngineRowOf maps one engine detection onto the report row.
func doctorEngineRowOf(detection engines.EngineDetection) doctorEngineRow {
	return doctorEngineRow{
		Engine:        detection.EngineName,
		Status:        string(detection.Status),
		Version:       detection.Version,
		Reason:        detection.Reason,
		ProbeEvidence: doctorProbeEvidenceRowsOf(detection.ProbeEvidence),
	}
}

// printDoctorReport prints the operator-message outcome: the verdict, every
// expected condition with its next step, the one defect class flagged as a
// defect. The complete record the debug guides' steps refer to is --json's.
func printDoctorReport(output io.Writer, report doctorReport, executionClassOverride string) error {
	for _, line := range doctorOutcomeLines(report, executionClassOverride) {
		if _, err := fmt.Fprintln(output, line); err != nil {
			return err
		}
	}
	return nil
}

// doctorOutcomeLines renders the report's outcome as operator messages, per
// the error-classification standard: every expected condition says what the
// node was doing, why it stopped, and the next step; the one defect class —
// the Docker check itself breaking — is flagged as the defect it is. No
// error report id is named here: a degraded verdict is this command's
// answer, not a reported failure, and naming an id nothing generated would
// be a lie.
func doctorOutcomeLines(report doctorReport, executionClassOverride string) []string {
	executionClassSentence := "workloads as directly supervised processes (the direct-process class)"
	if report.DeclaredExecutionClass == containers.ExecutionClassContainer {
		executionClassSentence = "container replicas"
	}

	// The provider listing first — the
	// `onprem-ai-node doctor` view of docs/architecture/hardware-detection.md: every known provider on its platform,
	// including the not-applicable ones with the platform reason, so an
	// operator asking "why don't I see Apple Metal on Linux?" gets the
	// answer before asking. The engine listing follows it: every
	// direct-process engine this node can start, checked for presence, so
	// an operator asking "is MLX-LM installed?" reads the answer the same
	// way.
	lines := append([]string{
		fmt.Sprintf("Platform: %s (%s)", report.Platform, report.Architecture),
	}, doctorProviderListingLines(report)...)
	lines = append(lines, doctorEngineListingLines(report)...)

	lines = append(lines, doctorMembershipLines(report.Membership)...)
	lines = append(lines, doctorConfigFilesLines(report.SettingsFiles)...)
	lines = append(lines, doctorProxyLines(report.Proxy)...)
	lines = append(lines, doctorTrustedAuthoritiesLines(report.TrustedCertificateAuthorities)...)
	if report.PanicOnOutOfMemory != nil {
		lines = append(lines, doctorPanicOnOutOfMemoryLines(*report.PanicOnOutOfMemory)...)
	}

	if report.Status == doctorStatusOK {
		return append(lines, fmt.Sprintf(
			"This inference node is working as configured: %d GPU(s) discovered, and it runs %s.",
			report.ComputeDeviceCount, executionClassSentence))
	}

	lines = append(lines, "This inference node is NOT working as configured:")

	// Cause 1 — no usable hardware provider: the node
	// can take no workloads until one of its providers is usable, and each
	// provider's own capability reasons say what to fix.
	usableProviders := 0
	for _, provider := range report.Providers {
		if provider.Usable {
			usableProviders++
		}
	}
	if usableProviders == 0 {
		lines = append(lines,
			"  - no usable GPU provider: every hardware provider on this node found no usable "+
				"GPU or failed its detection. Each provider's capability reasons are in the "+
				"report below; the node can take no workloads until one of them is usable.")
	}

	// Cause 2 — the Docker check needs attention. A probe
	// that broke is the defect class: no operator action fixes it, and the
	// debug guide sends the trace to support (docker-probe-failed, "a gap in
	// detection rather than a known host condition"). A pinned container
	// class the host cannot serve is the operator's own requirement
	// speaking: fix Docker or clear the pin.
	probe := report.DockerRuntimeProbeResult
	if probe.Status == containers.NodeStatusFailed {
		lines = append(lines,
			"  - the Docker check itself failed: this is a defect in this node's software, "+
				"not a problem on this host, and no operator action fixes it. Send the Docker "+
				"check trace from the report below to support.")
	} else if executionClassOverride == containers.ExecutionClassContainer &&
		probe.Status != containers.NodeStatusAvailable {
		reason := doctorText(probe.Message, probe.ReasonCode)
		if reason == "" {
			reason = "Docker is not usable on this host"
		}
		lines = append(lines, fmt.Sprintf(
			"  - this node is pinned to container replicas (EXECUTION_CLASS=container), but "+
				"Docker is not usable: %s. Fix Docker on this host or clear the pin, then run "+
				"this command again.", reason))
	}

	// Cause 3 — this node is not a member of a control plane: it never
	// joined, or the control plane removed it.
	if problem := report.Membership.Problem; problem != nil {
		lines = append(lines, "  - "+problem.Message)
	}

	// Cause 4 — the model weights carry a label the containers here may not
	// read (L6): every model start from them fails.
	lines = append(lines, doctorCachedFileSetDirectoryLabelLines(report.CachedFileSetDirectoryLabel)...)

	// The full verification's outcome, when it ran.
	if report.DockerContainerVerificationResult != nil {
		lines = append(lines, doctorVerificationLines(*report.DockerContainerVerificationResult)...)
	}
	return lines
}

// doctorVerificationLines renders the full verification's outcome: the
// passed case as what it proved, every failed reason with its next step —
// the debug guide's own fixes (inference-node-container-detection.md) — and
// the complete reason the verification recorded, never reduced to a code.
func doctorVerificationLines(verification doctorVerificationRow) []string {
	// The short-circuit: the Docker check did not pass, so the verification
	// never ran — its first check is skipped, and the cause above already
	// says why.
	if len(verification.Checks) > 0 && verification.Checks[0].Result == containers.CheckStatusSkipped {
		return []string{
			"  - the Docker verification did not run because the Docker check did not pass " +
				"(see above); fix that first, then run this command again.",
		}
	}
	if verification.Succeeded {
		return []string{
			"  - the Docker verification passed: the verification image was available, a " +
				"throwaway container with the GPUs attached ran to completion, and every " +
				"requested GPU path was visible inside it.",
		}
	}
	lines := []string{fmt.Sprintf(
		"  - the Docker verification failed: %s", doctorVerificationReasonSentence(doctorText(verification.ReasonCode)))}
	if detail := doctorText(verification.Message); detail != "" {
		lines = append(lines, fmt.Sprintf("    Docker's own report of what happened: %s", detail))
	}
	// A throwaway container that could not be removed is the one leftover
	// this command can leave — the operator has to remove it by hand, so
	// the message says so with the complete reason the removal failed.
	if verification.ContainerRemoved != nil && !*verification.ContainerRemoved {
		line := "    The throwaway container could not be removed afterwards"
		if removalDetail := doctorText(verification.ContainerRemovalDetail); removalDetail != "" {
			line += ": " + removalDetail
		}
		line += ". Remove it with Docker on this host; it carries this node's ownership labels."
		lines = append(lines, line)
	}
	return lines
}

// doctorVerificationReasonSentence is the operator meaning and next step of
// each verification reason code — the debug guide's own fixes in its own
// words (inference-node-container-detection.md's reason-code sections).
func doctorVerificationReasonSentence(reasonCode string) string {
	switch reasonCode {
	case containers.ReasonVerificationImageUnavailable:
		return "the verification image could not be obtained: a registry or network " +
			"problem, reported separately so it is never mistaken for a GPU problem. " +
			"Pre-pull the image on this host or allow the node to reach the registry, " +
			"then run this command again."
	case containers.ReasonVerificationContainerFailed:
		return "the verification container could not be created, started, or cleaned up. " +
			"The report below carries Docker's own error: device-request rejections " +
			"point at the GPU runtime fixes in the container detection debug guide, and " +
			"other failures usually indicate disk or resource limits."
	case containers.ReasonNvidiaRuntimeNotRegistered:
		return "the GPUs are not visible inside containers; the node reports NVIDIA " +
			"GPUs, but Docker exposes no route to them. Install the NVIDIA Container " +
			"Toolkit and register it (nvidia-ctk runtime configure --runtime=docker), " +
			"restart Docker, then run this command again."
	case containers.ReasonAMDGPUDevicesNotAvailable:
		return "the GPUs are not visible inside containers; the node reports AMD GPUs, " +
			"but /dev/kfd is not available to Docker. Install the AMD GPU driver stack " +
			"and check that /dev/kfd exists and is usable, then run this command again."
	case containers.ReasonGPUNotAvailableInDocker:
		return "the GPUs are not visible inside containers. The container detection " +
			"debug guide lists the fix per GPU vendor; apply it on this host, then run " +
			"this command again."
	default:
		// A code this rendering does not know still reaches the operator
		// whole, with the guide that decodes it.
		return "the GPUs are not visible inside containers (reason " + reasonCode + "). " +
			"The container detection debug guide lists the fix per reason code."
	}
}

// doctorText is the first non-empty of the report's optional texts — the
// message an operator should read before the code that classified it.
func doctorText(values ...*string) string {
	for _, value := range values {
		if value != nil && *value != "" {
			return *value
		}
	}
	return ""
}

// doctorProviderListingLines renders the provider listing: the platform
// headline, then every provider this platform knows, each with its overall
// verdict, capabilities, and for the not-applicable ones the platform
// reason — the full picture, one row set on every machine, the answer to
// "why is this provider missing?" printed before the question is asked.
func doctorProviderListingLines(report doctorReport) []string {
	var lines []string
	for _, provider := range report.Providers {
		if provider.Overall == "not_applicable" {
			lines = append(lines, fmt.Sprintf("  %s: not applicable (%s)",
				doctorProviderDisplayName(provider.Provider), provider.NotApplicableReason))
			continue
		}
		lines = append(lines, fmt.Sprintf("  %s: %s%s",
			doctorProviderDisplayName(provider.Provider),
			provider.Overall,
			doctorProviderSummaryParenthetical(provider)))
		// The version record: one line with every dependency's version the
		// gates read, the debugging pair an operator (or a developer
		// correlating a behavior with a stack change) copies whole.
		if versions := doctorDependencyVersionsSentence(provider); versions != "" {
			lines = append(lines, fmt.Sprintf("    Versions: %s", versions))
		}
		// A not-present provider's headline already carries its one reason;
		// its four uniformly not-checked capabilities would only repeat it.
		if provider.Overall != "not_present" {
			lines = append(lines, fmt.Sprintf("    Capabilities: %s", doctorCapabilitiesSentence(provider)))
		}
	}
	return lines
}

// doctorEngineListingLines renders the engine listing: one headline row and
// one line per checked engine — detected with its version, not detected
// with what was looked for, or the check-did-not-complete defect note. A
// report with no engines (none registered) lists nothing rather than an
// empty headline.
func doctorEngineListingLines(report doctorReport) []string {
	if len(report.Engines) == 0 {
		return nil
	}
	lines := []string{"  Inference engines (host processes):"}
	for _, engine := range report.Engines {
		lines = append(lines, fmt.Sprintf("    %s: %s",
			engines.EngineDisplayName(engine.Engine), doctorEngineSummarySentence(engine)))
	}
	return lines
}

// doctorEngineSummarySentence is one engine's verdict for the listing line.
func doctorEngineSummarySentence(engine doctorEngineRow) string {
	switch engine.Status {
	case string(engines.EngineDetectionStatusDetected):
		if engine.Version != "" {
			return "detected (version " + engine.Version + ")"
		}
		return "detected (version not reported)"
	case string(engines.EngineDetectionStatusNotDetected):
		return "not detected (" + engines.NotDetectedHeadline(engine.Reason) + ")"
	default:
		return "check did not complete (" + engineCheckIncompleteHeadline(engine.Reason) + ")"
	}
}

// engineCheckIncompleteHeadline is the first clause of the
// check-did-not-complete reason — the parenthetical an operator reads at a
// glance; the complete defect note is in the report below.
func engineCheckIncompleteHeadline(reason string) string {
	if cut := strings.Index(reason, ";"); cut > 0 {
		return reason[:cut]
	}
	return reason
}

// doctorDependencyVersionsSentence renders the dependency-version record:
// every dependency's operator-facing name with its version, in the order
// the gates reported them, comma-joined.
func doctorDependencyVersionsSentence(provider doctorProviderRow) string {
	if len(provider.DependencyVersions) == 0 {
		return ""
	}
	words := make([]string, 0, len(provider.DependencyVersions))
	for _, dependency := range provider.DependencyVersions {
		words = append(words, fmt.Sprintf("%s %s",
			hardware.DependencyVersionDisplayName(dependency.Name), dependency.Version))
	}
	return strings.Join(words, ", ")
}

// doctorDependencyVersionOf is one dependency's version by name.
func doctorDependencyVersionOf(provider doctorProviderRow, name string) (doctorDependencyVersionRow, bool) {
	for _, dependency := range provider.DependencyVersions {
		if dependency.Name == name {
			return dependency, true
		}
	}
	return doctorDependencyVersionRow{}, false
}

// doctorProviderDisplayName is the provider's operator-facing name.
func doctorProviderDisplayName(providerName string) string {
	switch providerName {
	case "nvidia":
		return "NVIDIA"
	case "amd":
		return "AMD GPU"
	case "intel":
		return "Intel GPU"
	case "apple-metal":
		return "Apple Metal"
	default:
		return providerName
	}
}

// doctorProviderSummaryParenthetical is the verdict's summary: what was
// found and what works — the GPU count, the driver version when the driver
// gate read it, and the container and health-monitoring verdicts, exactly
// the proposal's "fully capable (1 GPU, driver 595.71.05, Docker +
// toolkit, DCGM)".
func doctorProviderSummaryParenthetical(provider doctorProviderRow) string {
	if provider.Overall == "not_present" && provider.DeviceCount == 0 {
		reason := doctorNotPresentShortReason(provider)
		if reason != "" {
			return " (" + reason + ")"
		}
		return ""
	}
	var parts []string
	if provider.DeviceCount > 0 {
		noun := "GPU"
		if provider.DeviceCount != 1 {
			noun = "GPUs"
		}
		parts = append(parts, fmt.Sprintf("%d %s", provider.DeviceCount, noun))
	}
	if driver, ok := doctorDependencyVersionOf(provider, hardware.DependencyVersionDriver); ok {
		parts = append(parts, "driver "+driver.Version)
	}
	if capability, ok := doctorCapabilityOf(provider, "inference_container"); ok && capability.Status == "available" {
		parts = append(parts, "Docker + toolkit")
	}
	if capability, ok := doctorCapabilityOf(provider, "monitoring_device_health"); ok && capability.Status == "available" {
		parts = append(parts, "DCGM")
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// doctorNotPresentShortReason is the not-present headline's parenthetical:
// the first clause of the capability reason — what was not found — with the
// not-checked marker and the scan detail dropped; the headline states the
// absence, the JSON report carries the complete reason.
func doctorNotPresentShortReason(provider doctorProviderRow) string {
	for _, capability := range provider.Capabilities {
		if capability.Reason != "" {
			headline := strings.TrimPrefix(capability.Reason, "not checked: ")
			if scanner := strings.Index(headline, " (the node looked"); scanner > 0 {
				return headline[:scanner]
			}
			return headline
		}
	}
	return ""
}

// doctorCapabilityOf is one capability's row by name.
func doctorCapabilityOf(provider doctorProviderRow, name string) (doctorCapabilityRow, bool) {
	for _, capability := range provider.Capabilities {
		if capability.Name == name {
			return capability, true
		}
	}
	return doctorCapabilityRow{}, false
}

// doctorCapabilitiesSentence renders the capability list, the proposal's
// own shape: every capability with its mark, the short blocker in
// parentheses when it could not be tested.
func doctorCapabilitiesSentence(provider doctorProviderRow) string {
	words := make([]string, 0, len(provider.Capabilities))
	for _, capability := range provider.Capabilities {
		words = append(words, doctorCapabilityWord(capability))
	}
	return strings.Join(words, ", ")
}

// doctorCapabilityWord is one capability's rendered form: the label, the
// mark, and the short reason for the states that carry one.
func doctorCapabilityWord(capability doctorCapabilityRow) string {
	label := doctorCapabilityLabel(capability.Name)
	switch capability.Status {
	case "available":
		return label + " ✓"
	case "not_applicable":
		return label + " NOT APPLICABLE"
	case "not_checked":
		return label + " NOT CHECKED (" + doctorShortBlocker(capability.Reason) + ")"
	case "unavailable":
		return label + " ✗ (" + doctorShortBlocker(capability.Reason) + ")"
	default:
		return label + " " + capability.Status
	}
}

// doctorCapabilityLabel is the capability's operator-facing label.
func doctorCapabilityLabel(name string) string {
	switch name {
	case "inference_container":
		return "container inference"
	case "inference_direct_process":
		return "direct-process"
	case "monitoring_per_process":
		return "per-process monitoring"
	case "monitoring_device_health":
		return "hardware health (DCGM)"
	default:
		return name
	}
}

// doctorShortBlocker reduces a capability's reason to its headline clause —
// the parenthetical an operator reads at a glance, never the whole reason:
// the JSON report and the cause lines carry the complete text.
func doctorShortBlocker(reason string) string {
	if reason == "" {
		return "unknown reason"
	}
	// The reasons open with "not checked: <the blocker>" or the failure's
	// first clause; the first period, em dash, colon, or semicolon ends the
	// headline (the punctuation a reason's next step is joined with, in
	// whichever spelling its sentence used).
	headline := strings.TrimPrefix(reason, "not checked: ")
	// The earliest boundary wins: a product name like llama.cpp carries its
	// own period, and a later joiner may sit before it.
	cut := -1
	for _, boundary := range []string{".", " — ", ": ", "; "} {
		if at := strings.Index(headline, boundary); at > 0 && (cut < 0 || at < cut) {
			cut = at
		}
	}
	if cut > 0 {
		headline = headline[:cut]
	}
	return headline
}
