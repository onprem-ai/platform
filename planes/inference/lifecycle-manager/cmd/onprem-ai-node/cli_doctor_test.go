// Tests for `onprem-ai-node doctor`: the verdict computation, the
// operator-message rendering of every outcome against fake verification
// results — no Docker, no host, no database; the formatting functions are
// pure — and the JSON report's shape (the fields the debug guides send
// operators to).
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

// doctorTestProbe builds a Docker runtime probe result in the
// available/misconfigured/failed shapes: an available probe declares the
// container class and is retryable, exactly the real Probe's verdicts.
func doctorTestProbe(status string) containers.ProbeResult {
	executionClass := containers.ExecutionClassDirectProcess
	if status == containers.NodeStatusAvailable {
		executionClass = containers.ExecutionClassContainer
	}
	return containers.ProbeResult{
		ExecutionClass:      executionClass,
		NodeStatus:          status,
		Retryable:           true,
		DockerAPIVersion:    "1.51",
		DockerServerVersion: "29.6.1",
		Trace: []containers.CheckResult{
			{Name: "host-platform-supports-containers", Status: containers.CheckStatusPassed,
				Message: "operating_system=linux", ElapsedMilliseconds: 1},
		},
	}
}

// doctorTestVerification builds a full verification result, the shapes the
// shared implementation produces: all three checks passed, or a failure
// with its reason, or the short-circuit on a failed light probe.
func doctorTestVerification(
	succeeded bool, reasonCode, message string, firstCheckResult string,
) containers.VerificationResult {
	result := containers.CheckStatusPassed
	if !succeeded {
		result = containers.CheckStatusFailed
	}
	removed := true
	return containers.VerificationResult{
		Succeeded:  succeeded,
		ReasonCode: reasonCode,
		Message:    message,
		Checks: []containers.VerificationCheck{
			{Name: "docker-verification-image-available", Result: firstCheckResult,
				Detail: "image=busybox:1.36.1@sha256:abc", ElapsedMilliseconds: 120},
			{Name: "docker-verification-container-runs", Result: result,
				Detail: "the container ran", ElapsedMilliseconds: 340},
			{Name: "gpu-visible-inside-container", Result: result,
				Detail: "/dev/nvidia0", ElapsedMilliseconds: 12},
		},
		ContainerRemoved: &removed,
	}
}

// doctorTestReport assembles the report the formatting functions render.
func doctorTestReport(
	status string,
	probe containers.ProbeResult,
	verification *containers.VerificationResult,
	declaredExecutionClass string,
) doctorReport {
	report := doctorReport{
		Status:                 status,
		Version:                "1.2.3",
		ControlPlaneAddresses:  []string{"https://control-plane.example:8443"},
		DatabasePath:           "/data/onprem-ai/inference-node.sqlite",
		Platform:               "Linux",
		Architecture:           "amd64",
		ComputeDeviceCount:     2,
		DeclaredExecutionClass: declaredExecutionClass,
		Providers: []doctorProviderRow{
			{
				Provider:      "nvidia",
				Overall:       "fully_capable",
				Usable:        true,
				AccessBackend: "nvml",
				DependencyVersions: []doctorDependencyVersionRow{
					{Name: "driver", Version: "595.71.05"},
					{Name: "nvml-library", Version: "13.0.0"},
					{Name: "cuda", Version: "13.2"},
					{Name: "cuda-toolkit", Version: "12.4"},
					{Name: "nvidia-container-toolkit", Version: "1.19.1"},
					{Name: "dcgm-exporter", Version: "4.8.3"},
				},
				DeviceCount: 2,
				Devices: []doctorDeviceRow{{
					DeviceIdentifier: "GPU-abc", Vendor: "nvidia",
					ModelName: "NVIDIA RTX PRO 6000 Blackwell", PciIdentifier: "10de:2bb1",
					Usability: "usable",
				}},
				Capabilities: []doctorCapabilityRow{
					{Name: "inference_direct_process", Status: "available"},
					{Name: "inference_container", Status: "available"},
					{Name: "monitoring_per_process", Status: "available"},
					{Name: "monitoring_device_health", Status: "available"},
				},
			},
		},
		Engines: []doctorEngineRow{
			{
				Engine:  "INFERENCE_ENGINE_LLAMA_SERVER",
				Status:  "detected",
				Version: "b4500",
			},
			{
				Engine: "INFERENCE_ENGINE_MLX_LM",
				Status: "not_detected",
				Reason: "could not find the MLX-LM engine: the mlx_lm package is not installed for " +
					"this python3: install it on this node (for example `python3 -m pip install " +
					"mlx-lm`), then run `onprem-ai-node doctor` to confirm",
			},
			{
				Engine: "INFERENCE_ENGINE_OMLX",
				Status: "not_detected",
				Reason: "could not find the oMLX engine: the omlx command is not on PATH; install " +
					"oMLX on this node and put its omlx command on PATH, then run `onprem-ai-node " +
					"doctor` to confirm",
			},
			{
				Engine: "INFERENCE_ENGINE_OLLAMA",
				Status: "detected",
			},
		},
		DockerRuntimeProbeResult: doctorProbeResultRowOf(probe, doctorTestTime),
	}
	if verification != nil {
		verificationRow := doctorVerificationRowOf(*verification, doctorTestTime)
		report.DockerContainerVerificationResult = &verificationRow
	}
	return report
}

// doctorTestTime is fixed so the JSON's observed_at is assertable; the
// microsecond spelling is the timestamp shape the report's JSON carries.
var doctorTestTime = time.Date(2026, 9, 11, 12, 30, 5, 123456000, time.UTC)

// The verdict: "is this node working as configured?" — the computation and
// its reasoning.
func TestDoctorVerdictAnswersWorkingAsConfigured(t *testing.T) {
	available := doctorTestProbe(containers.NodeStatusAvailable)
	misconfigured := doctorTestProbe(containers.NodeStatusMisconfigured)
	failed := doctorTestProbe(containers.NodeStatusFailed)
	usableProviders := []doctorProviderRow{
		{Provider: "nvidia", Overall: "fully_capable", Usable: true},
	}
	noUsableProviders := []doctorProviderRow{
		{Provider: "nvidia", Overall: "not_present", Usable: false},
	}
	passedVerification := doctorTestVerification(true, "", "", containers.CheckStatusPassed)
	failedVerification := doctorTestVerification(
		false, containers.ReasonVerificationImageUnavailable,
		"Get \"https://registry-1.docker.io/v2/\": dial timeout",
		containers.CheckStatusFailed)

	cases := []struct {
		name                   string
		providers              []doctorProviderRow
		executionClassOverride string
		probe                  containers.ProbeResult
		verification           *containers.VerificationResult
		want                   bool
	}{
		{
			name:      "healthy: a usable provider, an available probe, no verification",
			providers: usableProviders, executionClassOverride: "auto",
			probe: available, want: true,
		},
		{
			name:      "direct-process with a misconfigured Docker is NOT a fault without a pin",
			providers: usableProviders, executionClassOverride: "auto",
			probe: misconfigured, want: true,
		},
		{
			name:      "a direct-process pin on a misconfigured Docker is legal",
			providers: usableProviders, executionClassOverride: containers.ExecutionClassDirectProcess,
			probe: misconfigured, want: true,
		},
		{
			name:      "a container pin the probe did not reach is a fault",
			providers: usableProviders, executionClassOverride: containers.ExecutionClassContainer,
			probe: misconfigured, want: false,
		},
		{
			name:      "a broken probe is always actionable",
			providers: usableProviders, executionClassOverride: "auto",
			probe: failed, want: false,
		},
		{
			name:      "no usable provider degrades the node",
			providers: noUsableProviders, executionClassOverride: "auto",
			probe: available, want: false,
		},
		{
			name:      "a failed verification degrades the node",
			providers: usableProviders, executionClassOverride: "auto",
			probe: available, verification: &failedVerification, want: false,
		},
		{
			name:      "a passed verification keeps a healthy node healthy",
			providers: usableProviders, executionClassOverride: "auto",
			probe: available, verification: &passedVerification, want: true,
		},
	}
	for _, testCase := range cases {
		if got := doctorVerdict(
			testCase.providers, testCase.executionClassOverride,
			testCase.probe, testCase.verification); got != testCase.want {
			t.Fatalf("%s: doctorVerdict() = %v, want %v", testCase.name, got, testCase.want)
		}
	}
}

// The healthy outcome is user-friendly: the verdict in operator terms, the
// class the node runs spelled out.
func TestDoctorOutcomeLinesHealthy(t *testing.T) {
	for _, class := range []struct {
		declared string
		want     string
	}{
		{containers.ExecutionClassContainer, "it runs container replicas."},
		{containers.ExecutionClassDirectProcess,
			"it runs workloads as directly supervised processes (the direct-process class)."},
	} {
		report := doctorTestReport(doctorStatusOK,
			doctorTestProbe(containers.NodeStatusAvailable), nil, class.declared)
		lines := doctorOutcomeLines(report, "auto")
		// The listing comes first (the platform headline and the provider
		// rows), the verdict is the last line.
		verdict := lines[len(lines)-1]
		if !strings.HasPrefix(verdict, "This inference node is working as configured: 2 GPU(s) discovered, and ") {
			t.Fatalf("healthy verdict line = %q", verdict)
		}
		if !strings.HasSuffix(verdict, class.want) {
			t.Fatalf("healthy verdict line = %q, want it to end with %q", verdict, class.want)
		}
		if !strings.HasPrefix(lines[0], "Platform: Linux (amd64)") {
			t.Fatalf("the listing opens with the platform headline: %q", lines[0])
		}
		joined := strings.Join(lines, "\n")
		if !strings.Contains(joined, "NVIDIA: fully_capable (2 GPUs, driver 595.71.05, Docker + toolkit, DCGM)") {
			t.Fatalf("the provider headline carries the summary: %q", joined)
		}
		if !strings.Contains(joined, "Capabilities: direct-process ✓, container inference ✓, per-process monitoring ✓, hardware health (DCGM) ✓") {
			t.Fatalf("the capability line carries every mark: %q", joined)
		}
		// The version record: one line with every dependency the gates read,
		// the debugging pair an operator copies whole.
		// The CUDA row is named for what it reads (the driver's ceiling)
		// and the host toolkit rides the same line with its verdict.
		if !strings.Contains(joined, "Versions: driver 595.71.05, NVML library 13.0.0, CUDA driver 13.2, CUDA toolkit 12.4, NVIDIA Container Toolkit 1.19.1, DCGM exporter 4.8.3") {
			t.Fatalf("the version record line carries every dependency: %q", joined)
		}
	}
}

// The engine listing: every direct-process engine this node can start,
// checked for presence — detected with the version the engine reports (or
// an honest "version not reported"), not detected with what was looked
// for. The complete reason with its install step stays in the report.
func TestDoctorOutcomeLinesListTheEngines(t *testing.T) {
	report := doctorTestReport(doctorStatusOK,
		doctorTestProbe(containers.NodeStatusAvailable), nil, containers.ExecutionClassDirectProcess)
	lines := doctorOutcomeLines(report, "auto")
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "  Inference engines (host processes):") {
		t.Fatalf("the listing must carry the engine headline: %q", joined)
	}
	if !strings.Contains(joined, "llama.cpp: detected (version b4500)") {
		t.Fatalf("a detected engine must carry its version: %q", joined)
	}
	if !strings.Contains(joined, "Ollama: detected (version not reported)") {
		t.Fatalf("a detected engine without a version must say so, never a blank: %q", joined)
	}
	if !strings.Contains(joined,
		"MLX-LM: not detected (the mlx_lm package is not installed for this python3)") {
		t.Fatalf("a not-detected engine must carry what was looked for: %q", joined)
	}
	if !strings.Contains(joined,
		"oMLX: not detected (the omlx command is not on PATH)") {
		t.Fatalf("a not-detected engine must carry what was looked for: %q", joined)
	}
	// The next step stays in the report, not the one-line listing.
	if strings.Contains(joined, "pip install mlx-lm") {
		t.Fatalf("the listing line must stay a headline; the install step is in the report: %q", joined)
	}
}

// A wedged engine check is the defect class: the line says the check did
// not complete and why, never "not detected".
func TestDoctorOutcomeLinesFlagAnIncompleteEngineCheck(t *testing.T) {
	report := doctorTestReport(doctorStatusOK,
		doctorTestProbe(containers.NodeStatusAvailable), nil, containers.ExecutionClassDirectProcess)
	report.Engines = []doctorEngineRow{{
		Engine: "INFERENCE_ENGINE_OLLAMA",
		Status: "unspecified",
		Reason: "the engine presence check did not complete (exceeded 5 seconds); this is a " +
			"defect in this node's software or a wedged engine install, not an absence; run " +
			"`onprem-ai-node doctor` on the node to watch the live check",
	}}
	lines := doctorOutcomeLines(report, "auto")
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "Ollama: check did not complete (the engine presence check did not complete (exceeded 5 seconds))") {
		t.Fatalf("an incomplete check must say so: %q", joined)
	}
	// Never masquerade as an absence.
	if strings.Contains(joined, "Ollama: not detected") {
		t.Fatalf("a wedged check must never read as not detected: %q", joined)
	}
	// The complete defect note is carried whole in the JSON record, where
	// the debug guides send the operator.
	var buffer bytes.Buffer
	if err := printJSONTo(&buffer, report); err != nil {
		t.Fatalf("printJSONTo() error = %v", err)
	}
	if !strings.Contains(buffer.String(), "defect in this node's software or a wedged engine install") {
		t.Fatalf("the defect note must survive into the report: %s", buffer.String())
	}
}

// No usable provider: an expected condition with its next step — each
// provider's own error is where to look.
func TestDoctorOutcomeLinesNoUsableProvider(t *testing.T) {
	report := doctorTestReport(doctorStatusDegraded,
		doctorTestProbe(containers.NodeStatusAvailable), nil, containers.ExecutionClassDirectProcess)
	report.Providers = []doctorProviderRow{
		{
			Provider: "nvidia", Overall: "not_present", Usable: false,
			Capabilities: []doctorCapabilityRow{
				{Name: "inference_direct_process", Status: "not_checked",
					Reason: "not checked: no NVIDIA GPU was found in this machine (the node looked at this machine's PCI device list for NVIDIA display controllers, at /dev/nvidia* device nodes, and at lspci)"},
			},
		},
	}
	lines := doctorOutcomeLines(report, "auto")
	causeLines := 0
	for _, line := range lines {
		if strings.HasPrefix(line, "  - no usable GPU provider") {
			causeLines++
		}
	}
	if causeLines != 1 {
		t.Fatalf("no-usable-provider lines = %v, want exactly one cause line", lines)
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "  - no usable GPU provider") {
			if !strings.Contains(line, "in the report below") {
				t.Fatalf("the next step must point at the report: %q", line)
			}
		}
	}
}

// A probe that broke is the defect class: flagged as a defect, support
// named, and no error report id claimed — a degraded verdict is this
// command's answer, and nothing generated a report.
func TestDoctorOutcomeLinesProbeFailedIsFlaggedAsADefect(t *testing.T) {
	probe := doctorTestProbe(containers.NodeStatusFailed)
	probe.ReasonCode = containers.ReasonDockerProbeFailed
	probe.Message = "the Docker runtime probe failed unexpectedly: boom"
	report := doctorTestReport(doctorStatusDegraded, probe, nil, containers.ExecutionClassDirectProcess)
	lines := doctorOutcomeLines(report, "auto")
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "defect in this node's software") {
		t.Fatalf("the defect class must be flagged as a defect: %q", joined)
	}
	if !strings.Contains(joined, "support") {
		t.Fatalf("the next step must name support: %q", joined)
	}
	if strings.Contains(joined, "error report") {
		t.Fatalf("no error report was generated for a verdict, so none may be claimed: %q", joined)
	}
	if !strings.Contains(joined, "trace from the report below") {
		t.Fatalf("the operator must be sent to the trace in the report: %q", joined)
	}
}

// A container pin the host cannot serve: the probe's own message carried
// whole, the operator's two ways out (fix Docker or clear the pin).
func TestDoctorOutcomeLinesPinnedContainerCarriesTheProbeMessage(t *testing.T) {
	probe := doctorTestProbe(containers.NodeStatusMisconfigured)
	probe.ReasonCode = containers.ReasonDaemonNotRunning
	probe.Message = "the Docker daemon is not running"
	report := doctorTestReport(doctorStatusDegraded, probe, nil, containers.ExecutionClassDirectProcess)
	lines := doctorOutcomeLines(report, containers.ExecutionClassContainer)
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "EXECUTION_CLASS=container") {
		t.Fatalf("the pin must be named: %q", joined)
	}
	if !strings.Contains(joined, probe.Message) {
		t.Fatalf("the probe's own message must be carried whole: %q", joined)
	}
	if !strings.Contains(joined, "Fix Docker on this host or clear the pin") {
		t.Fatalf("both ways out must be offered: %q", joined)
	}
	// The same probe without the pin is not a fault — no cause line (the
	// listing lines are not cause lines; they start with the platform or
	// two-space provider indentation, never "  - ").
	unpinned := doctorOutcomeLines(report, "auto")
	for _, line := range unpinned {
		if strings.HasPrefix(line, "  - ") {
			t.Fatalf("an unpinned misconfigured Docker needs no cause line: %v", unpinned)
		}
	}
}

// The verification outcomes, against fake results.
func TestDoctorVerificationLines(t *testing.T) {
	t.Run("passed", func(t *testing.T) {
		verification := doctorTestVerification(true, "", "", containers.CheckStatusPassed)
		lines := doctorVerificationLines(doctorVerificationRowOf(verification, doctorTestTime))
		if len(lines) != 1 || !strings.Contains(lines[0], "the Docker verification passed") {
			t.Fatalf("passed lines = %v", lines)
		}
		for _, proof := range []string{"image was available", "ran to completion", "visible inside it"} {
			if !strings.Contains(lines[0], proof) {
				t.Fatalf("the passed line must say what was proven (%s): %q", proof, lines[0])
			}
		}
	})
	t.Run("image unavailable carries the registry next step", func(t *testing.T) {
		verification := doctorTestVerification(false,
			containers.ReasonVerificationImageUnavailable,
			"Get \"https://registry-1.docker.io/v2/\": dial timeout",
			containers.CheckStatusFailed)
		lines := doctorVerificationLines(doctorVerificationRowOf(verification, doctorTestTime))
		joined := strings.Join(lines, "\n")
		if !strings.Contains(joined, "registry or network problem") {
			t.Fatalf("the reason's meaning must be named: %q", joined)
		}
		if !strings.Contains(joined, "Pre-pull the image") {
			t.Fatalf("the debug guide's fix must be the next step: %q", joined)
		}
		if !strings.Contains(joined, "dial timeout") {
			t.Fatalf("the complete reason must survive: %q", joined)
		}
	})
	t.Run("nvidia runtime carries the toolkit fix", func(t *testing.T) {
		verification := doctorTestVerification(false,
			containers.ReasonNvidiaRuntimeNotRegistered,
			"node reports NVIDIA GPUs but the daemon registers runtimes [] and no CDI spec directories",
			containers.CheckStatusFailed)
		lines := doctorVerificationLines(doctorVerificationRowOf(verification, doctorTestTime))
		joined := strings.Join(lines, "\n")
		if !strings.Contains(joined, "NVIDIA Container Toolkit") {
			t.Fatalf("the toolkit fix must be named: %q", joined)
		}
		if !strings.Contains(joined, "nvidia-ctk runtime configure --runtime=docker") {
			t.Fatalf("the guide's exact command must be the next step: %q", joined)
		}
	})
	t.Run("short-circuit says the Docker check comes first", func(t *testing.T) {
		verification := doctorTestVerification(false,
			containers.ReasonDaemonNotRunning,
			"full verification did not run because the light probe failed: the Docker daemon is not running",
			containers.CheckStatusSkipped)
		lines := doctorVerificationLines(doctorVerificationRowOf(verification, doctorTestTime))
		if len(lines) != 1 || !strings.Contains(lines[0], "did not run because the Docker check did not pass") {
			t.Fatalf("short-circuit lines = %v", lines)
		}
	})
	t.Run("a container that could not be removed is the operator's leftover", func(t *testing.T) {
		verification := doctorTestVerification(false,
			containers.ReasonVerificationContainerFailed,
			"verification container exited with code 1",
			containers.CheckStatusFailed)
		notRemoved := false
		verification.ContainerRemoved = &notRemoved
		verification.ContainerRemovalDetail = "container is being stopped"
		lines := doctorVerificationLines(doctorVerificationRowOf(verification, doctorTestTime))
		joined := strings.Join(lines, "\n")
		if !strings.Contains(joined, "could not be removed afterwards: container is being stopped") {
			t.Fatalf("the removal failure must carry its complete reason: %q", joined)
		}
		if !strings.Contains(joined, "Remove it with Docker on this host") {
			t.Fatalf("the operator must be told to remove it: %q", joined)
		}
	})
}

// The operator-message classification: no engineering vocabulary reaches
// the operator lines, in any outcome.
func TestDoctorOutcomeLinesUseNoEngineeringVocabulary(t *testing.T) {
	banned := []string{
		"lifecycle manager", "management stream", "compute device", "accelerator",
		"reconciler", "download queue", "signing policy", "pinned reference",
	}
	failedProbe := doctorTestProbe(containers.NodeStatusFailed)
	failedProbe.ReasonCode = containers.ReasonDockerProbeFailed
	failedProbe.Message = "the Docker runtime probe failed unexpectedly: boom"
	pinnedProbe := doctorTestProbe(containers.NodeStatusMisconfigured)
	pinnedProbe.ReasonCode = containers.ReasonDaemonNotRunning
	pinnedProbe.Message = "the Docker daemon is not running"
	failedVerification := doctorTestVerification(false,
		containers.ReasonGPUNotAvailableInDocker, "container output did not show requested GPU paths",
		containers.CheckStatusFailed)
	reports := []doctorReport{
		doctorTestReport(doctorStatusOK, doctorTestProbe(containers.NodeStatusAvailable), nil,
			containers.ExecutionClassContainer),
		doctorTestReport(doctorStatusOK, doctorTestProbe(containers.NodeStatusAvailable),
			&failedVerification, containers.ExecutionClassContainer),
		doctorTestReport(doctorStatusDegraded, failedProbe, nil, containers.ExecutionClassDirectProcess),
		doctorTestReport(doctorStatusDegraded, pinnedProbe, nil, containers.ExecutionClassDirectProcess),
		doctorTestReport(doctorStatusDegraded, doctorTestProbe(containers.NodeStatusAvailable),
			&failedVerification, containers.ExecutionClassDirectProcess),
	}
	// The missing weights label line (L6) is operator wording too.
	withMissingLabel := doctorTestReport(doctorStatusDegraded, doctorTestProbe(containers.NodeStatusAvailable),
		nil, containers.ExecutionClassContainer)
	withMissingLabel.CachedFileSetDirectoryLabel = doctorCachedFileSetDirectoryLabelRow{
		Directory: "/data/models", State: doctorLabelMissing, Label: "system_u:object_r:var_t:s0",
	}
	reports = append(reports, withMissingLabel)
	for index, report := range reports {
		override := "auto"
		if index == 3 {
			override = containers.ExecutionClassContainer
		}
		for _, line := range doctorOutcomeLines(report, override) {
			lower := strings.ToLower(line)
			for _, word := range banned {
				if strings.Contains(lower, word) {
					t.Fatalf("operator line names the internal vocabulary %q: %q", word, line)
				}
			}
		}
	}
}

// The JSON report is the field shape the debug guides send operators to.
func TestDoctorReportJSONShape(t *testing.T) {
	probe := doctorTestProbe(containers.NodeStatusAvailable)
	verification := doctorTestVerification(true, "", "", containers.CheckStatusPassed)
	report := doctorTestReport(doctorStatusOK, probe, &verification, containers.ExecutionClassContainer)
	report.DockerRuntimeProbeResult.ReasonCode = nil // available: no reason
	report.CachedFileSetDirectoryLabel = doctorCachedFileSetDirectoryLabelRow{
		Directory: "/var/lib/onprem-ai/cached-file-sets", State: doctorLabelLabelled,
		Label: "system_u:object_r:container_file_t:s0",
	}

	var buffer bytes.Buffer
	if err := printJSONTo(&buffer, report); err != nil {
		t.Fatalf("printJSONTo() error = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(buffer.Bytes(), &decoded); err != nil {
		t.Fatalf("the report is not valid JSON: %v\n%s", err, buffer.String())
	}
	for _, field := range []string{
		"status", "version", "control_plane_addresses", "database_path", "platform",
		"architecture", "providers", "engines",
		"compute_device_count", "declared_execution_class", "docker_runtime_probe_result",
		"docker_container_verification_result", "model_weights_label",
	} {
		if _, present := decoded[field]; !present {
			t.Fatalf("the report is missing the %q field:\n%s", field, buffer.String())
		}
	}
	labelRow, _ := decoded["model_weights_label"].(map[string]any)
	if labelRow["state"] != "labelled" || labelRow["directory"] != "/var/lib/onprem-ai/cached-file-sets" ||
		labelRow["label"] != "system_u:object_r:container_file_t:s0" {
		t.Fatalf("the model weights label row is wrong: %v", labelRow)
	}
	if decoded["status"] != "ok" || decoded["compute_device_count"] != float64(2) ||
		decoded["declared_execution_class"] != "container" {
		t.Fatalf("the report's verdict fields are wrong:\n%s", buffer.String())
	}
	if decoded["platform"] != "Linux" || decoded["architecture"] != "amd64" {
		t.Fatalf("the report's platform fields are wrong:\n%s", buffer.String())
	}
	providers, _ := decoded["providers"].([]any)
	first, _ := providers[0].(map[string]any)
	if first["provider"] != "nvidia" || first["overall"] != "fully_capable" ||
		first["usable"] != true || first["access_backend"] != "nvml" ||
		first["device_count"] != float64(2) {
		t.Fatalf("the provider row is wrong: %v", first)
	}
	dependencyVersions, _ := first["dependency_versions"].([]any)
	if len(dependencyVersions) != 6 {
		t.Fatalf("the dependency version rows are wrong: %v", dependencyVersions)
	}
	firstDependency, _ := dependencyVersions[0].(map[string]any)
	if firstDependency["name"] != "driver" || firstDependency["version"] != "595.71.05" {
		t.Fatalf("the first dependency version row is wrong: %v", firstDependency)
	}
	capabilities, _ := first["capabilities"].([]any)
	firstCapability, _ := capabilities[0].(map[string]any)
	if firstCapability["name"] != "inference_direct_process" ||
		firstCapability["status"] != "available" {
		t.Fatalf("the capability row is wrong: %v", firstCapability)
	}
	devices, _ := first["devices"].([]any)
	firstDevice, _ := devices[0].(map[string]any)
	if firstDevice["device_identifier"] != "GPU-abc" ||
		firstDevice["pci_identifier"] != "10de:2bb1" || firstDevice["usability"] != "usable" {
		t.Fatalf("the device row is wrong: %v", firstDevice)
	}
	// The engine rows: the contract engine name, the verdict, the version
	// (empty when the engine reports none), and the complete reason for
	// every verdict but detected.
	enginesField, _ := decoded["engines"].([]any)
	if len(enginesField) != 4 {
		t.Fatalf("the engine rows are wrong: %v", enginesField)
	}
	firstEngine, _ := enginesField[0].(map[string]any)
	if firstEngine["engine"] != "INFERENCE_ENGINE_LLAMA_SERVER" ||
		firstEngine["status"] != "detected" || firstEngine["version"] != "b4500" ||
		firstEngine["reason"] != "" {
		t.Fatalf("the detected engine row is wrong: %v", firstEngine)
	}
	secondEngine, _ := enginesField[1].(map[string]any)
	if secondEngine["status"] != "not_detected" || secondEngine["version"] != "" ||
		!strings.Contains(secondEngine["reason"].(string), "pip install mlx-lm") {
		t.Fatalf("the not-detected engine row is wrong: %v", secondEngine)
	}
	probeResult, _ := decoded["docker_runtime_probe_result"].(map[string]any)
	if probeResult["status"] != "available" || probeResult["execution_class"] != "container" ||
		probeResult["retryable"] != true || probeResult["reason_code"] != nil {
		t.Fatalf("the probe result row is wrong: %v", probeResult)
	}
	if probeResult["observed_at"] != "2026-09-11T12:30:05.123456+00:00" &&
		probeResult["observed_at"] != "2026-09-11T12:30:05.123456-00:00" {
		t.Fatalf("observed_at is not the microsecond-precision timestamp: %v", probeResult["observed_at"])
	}
	probeChecks, _ := probeResult["checks"].([]any)
	firstCheck, _ := probeChecks[0].(map[string]any)
	if firstCheck["name"] != "host-platform-supports-containers" ||
		firstCheck["result"] != "passed" || firstCheck["detail"] != "operating_system=linux" ||
		firstCheck["elapsed_milliseconds"] != float64(1) {
		t.Fatalf("the check row is wrong: %v", firstCheck)
	}
	verificationResult, _ := decoded["docker_container_verification_result"].(map[string]any)
	if verificationResult["succeeded"] != true || verificationResult["retryable"] != true ||
		verificationResult["reason_code"] != nil || verificationResult["container_removed"] != true {
		t.Fatalf("the verification row is wrong: %v", verificationResult)
	}
	verificationChecks, _ := verificationResult["checks"].([]any)
	if len(verificationChecks) != 3 {
		t.Fatalf("the verification carries all three checks: %v", verificationChecks)
	}

	// Without --verify-containers the key is absent: the report carries the
	// verification entry only when verification ran.
	withoutVerification := doctorTestReport(doctorStatusOK, probe, nil, containers.ExecutionClassContainer)
	buffer.Reset()
	if err := printJSONTo(&buffer, withoutVerification); err != nil {
		t.Fatalf("printJSONTo() error = %v", err)
	}
	if strings.Contains(buffer.String(), "docker_container_verification_result") {
		t.Fatalf("the verification key must be absent without --verify-containers:\n%s", buffer.String())
	}
}

// The printed output is the operator lines alone; the JSON record is
// --json's, printed alone so a script parses standard output whole.
func TestPrintDoctorReportOutput(t *testing.T) {
	probe := doctorTestProbe(containers.NodeStatusMisconfigured)
	probe.ReasonCode = containers.ReasonNvidiaRuntimeNotRegistered
	probe.Message = "node reports NVIDIA GPUs but the daemon registers runtimes [] and no CDI spec directories"
	verification := doctorTestVerification(false,
		containers.ReasonNvidiaRuntimeNotRegistered,
		"container output did not show requested GPU paths [/dev/nvidia]; output=empty",
		containers.CheckStatusFailed)
	report := doctorTestReport(doctorStatusDegraded, probe, &verification,
		containers.ExecutionClassDirectProcess)

	var buffer bytes.Buffer
	if err := printDoctorReport(&buffer, report, containers.ExecutionClassContainer); err != nil {
		t.Fatalf("printDoctorReport() error = %v", err)
	}
	output := buffer.String()
	// The provider listing opens the output (the platform headline first),
	// the verdict follows it, and the JSON record closes it.
	if !strings.HasPrefix(output, "Platform: Linux (amd64)\n") {
		t.Fatalf("the listing must open the output:\n%s", output)
	}
	if !strings.Contains(output, "This inference node is NOT working as configured:\n") {
		t.Fatalf("the verdict must follow the listing:\n%s", output)
	}
	if !strings.Contains(output, "the Docker verification failed") {
		t.Fatalf("the verification outcome must be rendered:\n%s", output)
	}
	if strings.Contains(output, "{\n  \"status\"") {
		t.Fatalf("the operator output must not carry the JSON record (that is --json's):\n%s", output)
	}
}

// A dial failure short-circuits the verification: the first check FAILED
// with the complete reason, the rest skipped.
func TestDoctorVerificationForDialFailure(t *testing.T) {
	result := doctorVerificationForDialFailure(
		errors.New("no Docker Engine API socket was found on this inference node"))
	if result.Succeeded || result.ReasonCode != containers.ReasonVerificationContainerFailed {
		t.Fatalf("the dial failure is a failed verification: %+v", result)
	}
	if len(result.Checks) != len(containers.AllVerificationCheckNames) {
		t.Fatalf("all three checks are recorded: %+v", result.Checks)
	}
	if result.Checks[0].Result != containers.CheckStatusFailed ||
		!strings.Contains(result.Checks[0].Detail, "no Docker Engine API socket was found") {
		t.Fatalf("the first check carries the dial's complete reason: %+v", result.Checks[0])
	}
	for _, check := range result.Checks[1:] {
		if check.Result != containers.CheckStatusSkipped ||
			check.Detail != "short-circuited by docker-verification-container-failed" {
			t.Fatalf("the rest are skipped, naming what stopped them: %+v", check)
		}
	}
}

// The observing provider records the detection the registry ran, and an
// unrecorded one is the registry's own timeout verdict — the unspecified
// detection with every capability not_checked.
func TestObservingProviderRecordsTheDetection(t *testing.T) {
	inner := &doctorFakeProvider{
		name: "nvidia",
		detection: hardware.ProviderDetection{
			ProviderName: "nvidia", Overall: hardware.DetectionStatusFullyCapable,
			AccessBackend: "nvml",
		},
	}
	observer := &observingProvider{inner: inner}
	if observer.ProviderName() != "nvidia" {
		t.Fatalf("name = %q", observer.ProviderName())
	}
	if got := observer.recordedDetection(); got.Overall != hardware.DetectionStatusUnspecified {
		// Nothing probed yet: the registry's 5-second bound is the verdict.
		t.Fatalf("unrecorded detection = %+v, want the timeout verdict", got.Overall)
	}
	for _, capability := range observer.recordedDetection().Capabilities {
		if capability.Status != hardware.CapabilityStatusNotChecked {
			t.Fatalf("timeout capability %s = %q, want not_checked", capability.Name, capability.Status)
		}
	}
	// The registry's probe call runs through the wrapper; the fake ignores
	// the context, so a background one stands in for the registry's.
	observer.Probe(context.Background())
	got := observer.recordedDetection()
	if got.Overall != hardware.DetectionStatusFullyCapable || got.AccessBackend != "nvml" {
		t.Fatalf("recorded detection = %+v", got)
	}
}

// doctorFakeProvider is a hardware provider fake: one canned detection.
type doctorFakeProvider struct {
	name      string
	detection hardware.ProviderDetection
}

func (p *doctorFakeProvider) ProviderName() string { return p.name }

func (p *doctorFakeProvider) Probe(context.Context) hardware.ProviderDetection { return p.detection }

func (p *doctorFakeProvider) Discover(context.Context, hardware.ProviderDetection) (
	[]domain.ComputeDeviceObservation, error,
) {
	return nil, nil
}

func (p *doctorFakeProvider) Sample(context.Context, hardware.ProviderDetection) (
	[]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error,
) {
	return nil, nil, nil
}

func (p *doctorFakeProvider) Close(context.Context) error { return nil }
