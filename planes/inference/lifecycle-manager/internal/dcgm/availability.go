// Gate 4's probe: whether DCGM health monitoring is available on this host.
// The cheap, bounded facts — a dcgm-exporter binary on PATH, or the pinned
// exporter image already present in this host's Docker image store — answer
// available; neither present answers unavailable with the reason and the
// next step. The manager that starts after the gate completes the story: it
// pulls the pinned image when the driver and Docker gates passed, so a
// first-boot "unavailable" is the honest before-the-pull state and the next
// detection pass sees the pulled image.

package dcgm

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
)

// The availability backends, in probe order.
const (
	backendBinary    = "binary"
	backendContainer = "container"
)

// Availability is gate 4's answer for one host.
type Availability struct {
	// Available says DCGM health monitoring can run on this host.
	Available bool
	// Backend is what makes it available: "binary" (a dcgm-exporter binary
	// on PATH) or "container" (the pinned exporter image is present in this
	// host's Docker image store); empty when not available.
	Backend string
	// ExporterVersion is the DCGM exporter's version as the gate read it —
	// the pinned image's tag when the container backend answered ("4.8.3");
	// empty for the binary backend (nothing reads a host binary's version)
	// and when not available. The dependency-version record carries it so
	// the panel, `onprem-ai-node doctor`, and any debugging record read the version
	// of the exporter that is actually serving.
	ExporterVersion string
	// Reason is the complete operator-facing reason when not available,
	// with the next step; empty when available.
	Reason string
	// Detail is the technical detail behind the verdict (the image
	// reference found, the inspect error), for the log and the doctor's
	// report; never a substitute for Reason.
	Detail string
}

// ProbeAvailability answers gate 4 for one host: a dcgm-exporter binary on
// PATH, or the pinned exporter image present in the local Docker image
// store. The dial seam is the same client construction the node's own
// Docker wiring uses; a dial failure is Docker being unreachable, which the
// gate's caller (the container gate) reports first — here it is carried
// whole, never swallowed.
func ProbeAvailability(
	ctx context.Context,
	dial func() (containers.DockerClient, error),
	imageReference string,
) Availability {
	// A host binary: the exporter installed outside Docker (a package
	// manager install, a manual deployment). Its presence is enough for the
	// capability; the manager runs the container route, so a binary-only
	// host reports available with the binary named for the operator.
	if path, err := execLookPath("dcgm-exporter"); err == nil && path != "" {
		return Availability{
			Available: true,
			Backend:   backendBinary,
			Detail:    fmt.Sprintf("dcgm-exporter binary at %s", path),
		}
	}

	client, dialErr := dial()
	if dialErr != nil {
		return Availability{
			Reason: "the DCGM health monitoring container could not be checked: the Docker " +
				"daemon on this host could not be reached (" + dialErr.Error() + "); fix Docker " +
				"first (the container capability's reason says how), then run `onprem-ai-node " +
				"doctor` again",
			Detail: dialErr.Error(),
		}
	}
	if client != nil {
		// The probe's client is short-lived: the dial seam returns the
		// shared interface, whose concrete type carries a Close; closing
		// through the optional interface keeps the seam's signature honest.
		defer closeDockerClient(client)
	}
	inspectCtx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	_, inspectErr := client.InspectImage(inspectCtx, imageReference)
	if inspectErr == nil {
		return Availability{
			Available:       true,
			Backend:         backendContainer,
			ExporterVersion: versionFromImageReference(imageReference),
			Detail:          fmt.Sprintf("the pinned DCGM exporter image %s is present in this host's Docker image store", imageReference),
		}
	}
	if inspectErr != nil && !isNotFound(inspectErr) {
		return Availability{
			Reason: "the DCGM health monitoring container could not be checked: this host's " +
				"Docker daemon answered the image check with an error (" + inspectErr.Error() +
				"); the node's health monitoring stays off until the image can be checked, and " +
				"inference itself is unaffected",
			Detail: inspectErr.Error(),
		}
	}
	// Neither fact held: no binary, no local image. The node pulls and
	// starts the exporter automatically once the NVIDIA driver and Docker
	// gates pass, so this is the before-the-pull state on a first boot —
	// and a persistent state when the pull cannot complete (an unreachable
	// registry). Both are honest in one reason: what is missing, what the
	// node does about it, and what the operator does if it persists.
	return Availability{
		Reason: "hardware health monitoring is unavailable: no dcgm-exporter binary is on this " +
			"host's PATH and the pinned DCGM exporter image " + imageReference + " is not in this " +
			"host's Docker image store yet. The node pulls and starts it automatically when the " +
			"NVIDIA driver and Docker are available; if it stays unavailable, make sure this host " +
			"can reach its image registry (docker pull " + imageReference + " shows the reason), " +
			"then run `onprem-ai-node doctor` again",
		Detail: "no dcgm-exporter binary on PATH; image not present locally",
	}
}

// operationTimeout bounds each daemon call the probe makes.
const operationTimeout = 5 * time.Second

// execLookPath is the PATH lookup seam, injectable for tests.
var execLookPath = exec.LookPath

// isNotFound says a Docker call answered 404 — for the image inspect, the
// image simply not being present locally.
func isNotFound(err error) bool {
	var notFound *containers.DockerNotFoundError
	return errors.As(err, &notFound)
}

// versionFromImageReference reads the exporter's version out of the image
// reference: the tag between the last colon and the digest —
// "nvidia/dcgm-exporter:4.8.3@sha256:…" → "4.8.3", a registry-qualified
// reference's port colon included in the search so the tag still wins.
// Empty when the reference carries no tag (digest-only): nothing is
// invented.
func versionFromImageReference(imageReference string) string {
	reference := imageReference
	if digest := strings.Index(reference, "@"); digest > 0 {
		reference = reference[:digest]
	}
	if tag := strings.LastIndex(reference, ":"); tag >= 0 {
		return reference[tag+1:]
	}
	return ""
}

// DefaultExporterImage is the pinned DCGM exporter image this node runs
// (docs/architecture/gpu-observability.md, "Device health: NVML counters
// and the DCGM exporter"), tag and sha256 digest together so what lands is
// what was verified.
const DefaultExporterImage = "nvidia/dcgm-exporter:4.8.3@sha256:613ab03c11d442fd960ff515f547e9921537454a712d08160bc8f677f89f1c35"

// ExporterImageOrDefault resolves the configured exporter image: a blank
// setting means the pinned default, one resolution every wiring site shares
// (the setting's own validation already refused an unpinned non-blank
// value).
func ExporterImageOrDefault(configured string) string {
	if trimmed := strings.TrimSpace(configured); trimmed != "" {
		return trimmed
	}
	return DefaultExporterImage
}

// closeDockerClient closes a dialed client when its concrete type carries a
// Close (the engine client does); a client without one is left to its own
// ownership rules.
func closeDockerClient(client containers.DockerClient) {
	if closer, ok := client.(interface{ Close() }); ok {
		closer.Close()
	}
}
