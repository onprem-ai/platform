// On-demand Docker verification using a short-lived GPU container.
// Verification never returns an error: a failed verification is a result
// with the complete reason, never an exception into startup.

package containers

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// AllVerificationCheckNames is every on-demand verification check, in order.
var AllVerificationCheckNames = []string{
	"docker-verification-image-available",
	"docker-verification-container-runs",
	"gpu-visible-inside-container",
}

// VerificationCheck is one verification check's outcome.
type VerificationCheck struct {
	Name                string
	Result              string
	Detail              string
	ElapsedMilliseconds int
}

// VerificationResult is the whole verification's outcome.
type VerificationResult struct {
	Succeeded              bool
	ReasonCode             string
	Message                string
	Checks                 []VerificationCheck
	ContainerRemoved       *bool
	ContainerRemovalDetail string
}

// verificationContainerName is the Docker name of the verification
// container: one name, so a leftover from a crashed verification surfaces
// as a name conflict on the next run (the honest error, naming the
// leftover) and reads as this node's own in `docker ps`.
const verificationContainerName = "onprem-ai-verification"

// verificationContainerLabels builds the verification container's
// ownership labels: the node's own identity key the startup sweep lists
// by, so debris from a crash mid-verification is swept at the next start
// exactly like an orphaned replica container.
func verificationContainerLabels(inferenceNodeID string) map[string]string {
	return map[string]string{LabelInferenceNodeID: inferenceNodeID}
}

// VerifyDockerContainers runs full verification after a successful light
// probe. The caller owns the client (the same socket resolution the probe
// used) and names this node's identity: the verification container carries
// the node's ownership label and a name of its own, so a crash
// mid-verification leaves debris the node's own startup sweep finds (and
// an operator sees in `docker ps`) instead of an anonymous container no
// sweep can discover. The container is always removed, and a failed
// removal is reported, never swallowed.
func VerifyDockerContainers(
	ctx context.Context,
	client DockerClient,
	inferenceNodeID string,
	devices []domain.ComputeDevice,
	lightProbe ProbeResult,
	verificationImage string,
	timeoutSeconds float64,
) VerificationResult {
	checks := make([]VerificationCheck, 0, len(AllVerificationCheckNames))
	reasonCode := ""
	message := ""
	containerID := ""
	expectedMarkers := []string{}
	var containerRemoved *bool
	containerRemovalDetail := ""

	// Every check detail is redacted at construction: one redacted line,
	// capped at the default limit.
	addCheck := func(name, result, detail string, elapsed int) {
		checks = append(checks, VerificationCheck{
			Name:                name,
			Result:              result,
			Detail:              redaction.RedactSensitiveDetailLine(detail, redaction.DefaultDetailLineLimit),
			ElapsedMilliseconds: elapsed,
		})
	}
	skipped := func(name, shortCircuitedBy string) {
		addCheck(name, CheckStatusSkipped, "short-circuited by "+shortCircuitedBy, 0)
	}
	passOrFail := func() string {
		if reasonCode != "" {
			return CheckStatusFailed
		}
		return CheckStatusPassed
	}

	if lightProbe.NodeStatus != NodeStatusAvailable {
		// The skip detail is redacted at construction.
		detail := redaction.RedactSensitiveDetailLine(
			fmt.Sprintf(
				"full verification did not run because the light probe failed: %s",
				firstNonEmpty(lightProbe.ReasonCode, lightProbe.Message, "unknown reason"),
			),
			redaction.DefaultDetailLineLimit,
		)
		for _, name := range AllVerificationCheckNames {
			skipped(name, "docker-light-probe")
		}
		return verificationResult(false, lightProbe.ReasonCode, detail, checks, nil, "")
	}

	// Check 1: the verification image is available (a pull that completes
	// is the proof; reading the whole stream is what exposes an error
	// embedded in an HTTP 200).
	timer := startCheck()
	if _, err := client.PullImage(ctx, verificationImage); err != nil {
		reasonCode = ReasonVerificationImageUnavailable
		message = err.Error()
	}
	detail := message
	if detail == "" {
		detail = "image=" + verificationImage
	}
	addCheck(AllVerificationCheckNames[0], passOrFail(), detail, timer.elapsedMilliseconds())

	// Check 2: a container with the GPU device request runs to completion.
	if reasonCode == "" {
		timer := startCheck()
		daemonFacts, infoErr := client.DaemonFacts(ctx)
		if infoErr == nil {
			gpus, configErr := GPUDeviceMappingFor(devices, daemonFacts)
			if configErr != nil {
				infoErr = configErr
			} else {
				expectedMarkers = gpus.markers
				created, createErr := client.CreateContainer(ctx, verificationCreateRequest(
					inferenceNodeID, verificationImage, gpus))
				if createErr != nil {
					infoErr = createErr
				} else {
					containerID = created
					if startErr := client.StartContainer(ctx, containerID); startErr != nil {
						infoErr = startErr
					} else {
						inspection, waitErr := waitForContainerExit(ctx, client, containerID, timeoutSeconds)
						if waitErr != nil {
							infoErr = waitErr
						} else {
							exitCode := intOrZero(inspection.ExitCode)
							stateError := inspection.StateError
							if exitCode != 0 || strings.TrimSpace(stateError) != "" {
								// The logs enrich an already-failing
								// message; a read that fails says so,
								// never "none" — which would claim the
								// container wrote nothing.
								logsText := "none"
								logs, logsErr := client.ContainerLogs(ctx, containerID, 0)
								if logsErr != nil {
									logsText = fmt.Sprintf("<logs unavailable: %s>", logsErr.Error())
								} else if trimmed := strings.TrimSpace(string(logs)); trimmed != "" {
									logsText = trimmed
								}
								infoErr = fmt.Errorf(
									"verification container exited with code %d; state_error=%s; logs=%s",
									exitCode, firstNonEmpty(strings.TrimSpace(stateError), "none"),
									logsText,
								)
							}
						}
					}
				}
			}
		}
		if infoErr != nil {
			reasonCode = ReasonVerificationContainerFailed
			message = infoErr.Error()
		}
		addCheck(AllVerificationCheckNames[1], passOrFail(), message, timer.elapsedMilliseconds())
	} else {
		skipped(AllVerificationCheckNames[1], checks[0].Name)
	}

	// Check 3: the GPU device paths are visible inside the container.
	if reasonCode == "" {
		timer := startCheck()
		logs, logsErr := client.ContainerLogs(ctx, containerID, 0)
		if logsErr != nil {
			// A log read that failed is not evidence about the GPUs: it
			// once masqueraded as "every marker missing" and sent the
			// operator to reinstall the NVIDIA Container Toolkit for what
			// was actually a Docker API read failure. The read's own
			// reason is the check's failure.
			reasonCode = ReasonVerificationContainerFailed
			message = fmt.Sprintf(
				"could not read the verification container's output to check the GPU paths: %s",
				logsErr.Error())
			detail = message
		} else {
			trimmed := strings.TrimSpace(string(logs))
			var missing []string
			for _, marker := range expectedMarkers {
				if !strings.Contains(trimmed, marker) {
					missing = append(missing, marker)
				}
			}
			if len(missing) > 0 {
				failure := fmt.Errorf(
					"container output did not show requested GPU paths %v; output=%s",
					missing, firstNonEmpty(trimmed, "empty"),
				)
				reasonCode = verificationGPUReason(devices)
				message = failure.Error()
				detail = message
			} else {
				detail = trimmed
			}
			if detail == "" {
				detail = "node reports no GPUs"
			}
		}
		addCheck(AllVerificationCheckNames[2], passOrFail(), detail, timer.elapsedMilliseconds())
	} else {
		skipped(AllVerificationCheckNames[2], checks[1].Name)
	}

	// The verification container is always removed; a failed removal with
	// no earlier failure is itself the verification's failure.
	if containerID != "" {
		if removeErr := client.RemoveContainer(ctx, containerID, true); removeErr != nil {
			removed := false
			containerRemoved = &removed
			// The removal detail is redacted at construction.
			containerRemovalDetail = redaction.RedactSensitiveDetailLine(
				removeErr.Error(), redaction.DefaultDetailLineLimit)
			if reasonCode == "" {
				reasonCode = ReasonVerificationContainerFailed
				message = "verification container cleanup failed: " + containerRemovalDetail
			}
		} else {
			removed := true
			containerRemoved = &removed
		}
	}

	// The result's message is redacted like every failure message is.
	return verificationResult(
		reasonCode == "", reasonCode,
		redaction.RedactSensitiveDetailLine(message, redaction.DefaultDetailLineLimit),
		checks, containerRemoved, containerRemovalDetail,
	)
}

// verificationGPUReason picks the reason code for a GPU-invisible failure
// from the vendors the node reports: each vendor has its own remedy.
func verificationGPUReason(devices []domain.ComputeDevice) string {
	vendors := map[string]bool{}
	for _, device := range gpuDevices(devices) {
		if device.Vendor != nil && *device.Vendor != "" {
			vendors[*device.Vendor] = true
		}
	}
	switch {
	case len(vendors) == 1 && vendors["nvidia"]:
		return ReasonNvidiaRuntimeNotRegistered
	case len(vendors) == 1 && vendors["amd"]:
		return ReasonAMDGPUDevicesNotAvailable
	default:
		return ReasonGPUNotAvailableInDocker
	}
}

// verificationCreateRequest is the verification container's create request.
// The ownership label makes the container findable: this node's startup
// sweep lists containers by the label. The container is named
// verificationContainerName, as Docker takes a name: the request's name
// query, which every replica container is named by too.
func verificationCreateRequest(inferenceNodeID, verificationImage string, gpus GPUDeviceMapping) ContainerCreateRequest {
	return ContainerCreateRequest{containerName: verificationContainerName, body: map[string]any{
		"Labels":       verificationContainerLabels(inferenceNodeID),
		"Image":        verificationImage,
		"Cmd":          visibilityCommand(gpus.markers),
		"AttachStdout": true,
		"AttachStderr": true,
		"HostConfig":   gpus.hostConfig(),
	}}
}

// visibilityCommand is what the verification container runs: one line per
// expected device path, printing every path that exists.
func visibilityCommand(markers []string) []string {
	observations := []string{}
	has := func(marker string) bool {
		for _, candidate := range markers {
			if candidate == marker {
				return true
			}
		}
		return false
	}
	if has("/dev/nvidia") {
		observations = append(observations, `for path in /dev/nvidia*; do [ -e "$path" ] && echo "$path"; done`)
	}
	if has("/dev/kfd") {
		observations = append(observations, `[ -c /dev/kfd ] && echo /dev/kfd || true`)
	}
	if has("/dev/dri/") {
		observations = append(observations, `for path in /dev/dri/*; do [ -e "$path" ] && echo "$path"; done`)
	}
	script := "echo no-gpus-reported"
	if len(observations) > 0 {
		script = strings.Join(observations, "; ")
	}
	return []string{"sh", "-c", script}
}

// waitForContainerExit polls the container until it exits; a container that
// never exits within the timeout is a failure with the complete reason.
func waitForContainerExit(ctx context.Context, client DockerClient, containerID string, timeoutSeconds float64) (ContainerInspection, error) {
	deadline := time.Now().Add(time.Duration(timeoutSeconds * float64(time.Second)))
	for {
		inspection, err := client.InspectContainer(ctx, containerID)
		if err != nil {
			return ContainerInspection{}, err
		}
		running := inspection.Running
		status := inspection.StateWord
		if !running && (status == "exited" || status == "dead") {
			return inspection, nil
		}
		if time.Now().After(deadline) {
			return ContainerInspection{}, fmt.Errorf(
				"verification container %s did not exit within %v seconds (state %s)",
				shortID(containerID), timeoutSeconds, firstNonEmpty(status, "unknown"),
			)
		}
		// The poll gap honours the caller's context: a cancelled
		// verification stops within one interval instead of sleeping it
		// out.
		select {
		case <-ctx.Done():
			return ContainerInspection{}, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func verificationResult(
	succeeded bool,
	reasonCode, message string,
	checks []VerificationCheck,
	containerRemoved *bool,
	containerRemovalDetail string,
) VerificationResult {
	return VerificationResult{
		Succeeded:              succeeded,
		ReasonCode:             reasonCode,
		Message:                message,
		Checks:                 checks,
		ContainerRemoved:       containerRemoved,
		ContainerRemovalDetail: containerRemovalDetail,
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
