// The engine presence detection: one check per registered direct-process
// engine, through the adapter's own Discover — the same probe a replica
// launch runs, so the node's report and a launch can never disagree about
// whether an engine is installed. The node runs it once at startup and
// carries the outcome in NodeHello's capabilities, and `onprem-ai-node doctor` runs it
// for its live listing, so the panel answers "which engines were looked
// for, which were found, and in what version" the same way the doctor does.
//
// The three-state vocabulary mirrors the provider detection's honesty: an
// engine that is not installed is a fact with a next step; a check that
// never completed is a defect in this node's software or a wedged engine
// install, never an absence, and is reported as exactly that.

package engines

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/probeevidence"
)

// detectionTimeout bounds every engine's presence probe, mirroring the
// hardware registry's own per-provider bound.
const detectionTimeout = 5 * time.Second

// EngineDetectionStatus is one engine's presence-check verdict.
type EngineDetectionStatus string

// The engine-detection status values.
const (
	// EngineDetectionStatusDetected: the engine is installed and launchable
	// as a host process.
	EngineDetectionStatusDetected EngineDetectionStatus = "detected"
	// EngineDetectionStatusNotDetected: the engine is not installed on this
	// node; Reason carries what was looked for and the next step.
	EngineDetectionStatusNotDetected EngineDetectionStatus = "not_detected"
	// EngineDetectionStatusUnspecified is the verdict a check that never
	// completed carries (a timeout): not an absence. The timeout wrapper is
	// the only writer; an adapter's Discover always answers detected or
	// errors with a not-detected reason.
	EngineDetectionStatusUnspecified EngineDetectionStatus = "unspecified"
)

// EngineDetection is one engine's presence-check outcome: the contract
// engine name, the verdict, the engine's own version spelling when it is
// installed and reports one, the complete operator-facing reason for every
// verdict but detected, and the probe evidence — what the node ran and what
// came back, always.
type EngineDetection struct {
	// EngineName is the contract engine name, "INFERENCE_ENGINE_LLAMA_SERVER".
	EngineName string
	// Status is the presence-check verdict.
	Status EngineDetectionStatus
	// Version is the engine's own version spelling ("0.22.0", "b1234"),
	// empty when the installed engine reports none.
	Version string
	// Reason is the complete operator-facing text: what was looked for and
	// the next step when not detected, the defect note when unspecified,
	// empty when detected.
	Reason string
	// ProbeEvidence is what the node ran to find this engine and what came
	// back, in the order the adapter ran the probes. A timed-out check has
	// none: the probe never came back with an answer to record.
	ProbeEvidence []probeevidence.Evidence
}

// DetectEngines probes every registered engine through its own Discover,
// in parallel, each bounded by detectionTimeout, and reports the outcomes
// in the registry's display order (the sorted engine names) — the
// composition root's one source for NodeHello's engine detections and the
// doctor's listing. The registry snapshot is taken under one lock that is
// released before anything probes: RegisteredEngines takes the same mutex,
// so calling it while holding it would deadlock the node's startup.
func DetectEngines(ctx context.Context) []EngineDetection {
	registryMutex.Lock()
	names := make([]string, 0, len(registry))
	for name := range registry {
		names = append(names, name)
	}
	sort.Strings(names)
	providers := make([]EngineProvider, 0, len(names))
	for _, name := range names {
		providers = append(providers, registry[name])
	}
	registryMutex.Unlock()
	return detectEngines(ctx, providers)
}

// detectEngines probes the given providers in parallel, each bounded by
// detectionTimeout, preserving the caller's order in the result.
func detectEngines(ctx context.Context, providers []EngineProvider) []EngineDetection {
	detections := make([]EngineDetection, len(providers))
	var waitGroup sync.WaitGroup
	for index, provider := range providers {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			detections[index] = detectOneEngine(ctx, provider)
		}()
	}
	waitGroup.Wait()
	return detections
}

// detectOneEngine runs one engine's presence probe inside its timeout and
// maps the outcome onto the detection vocabulary: Discover's error is the
// not-detected reason (the adapter's own operator-facing text), a probe
// that never came back is the defect class, never an absence.
func detectOneEngine(ctx context.Context, provider EngineProvider) EngineDetection {
	ctxWithTimeout, cancel := context.WithTimeout(ctx, detectionTimeout)
	defer cancel()
	finished := make(chan EngineDetection, 1)
	go func() {
		discovery, err := provider.Discover(ctxWithTimeout)
		if err != nil {
			finished <- EngineDetection{
				EngineName:    provider.EngineName(),
				Status:        EngineDetectionStatusNotDetected,
				Reason:        err.Error(),
				ProbeEvidence: discovery.ProbeEvidence,
			}
			return
		}
		finished <- EngineDetection{
			EngineName:    provider.EngineName(),
			Status:        EngineDetectionStatusDetected,
			Version:       discovery.Version,
			ProbeEvidence: discovery.ProbeEvidence,
		}
	}()
	select {
	case detection := <-finished:
		return detection
	case <-ctxWithTimeout.Done():
		if ctxWithTimeout.Err() == context.DeadlineExceeded {
			return timedOutEngineDetection(provider.EngineName(), "exceeded 5 seconds")
		}
		return timedOutEngineDetection(provider.EngineName(), ctxWithTimeout.Err().Error())
	}
}

// timedOutEngineDetection is the detection recorded when an engine's probe
// never came back inside its timeout: no verdict at all, the defect note
// naming the check that did not complete, so "the check could not finish"
// never masquerades as an absence.
func timedOutEngineDetection(engineName, reason string) EngineDetection {
	return EngineDetection{
		EngineName: engineName,
		Status:     EngineDetectionStatusUnspecified,
		Reason: "the engine presence check did not complete (" + reason + "); this is a defect " +
			"in this node's software or a wedged engine install, not an absence; run " +
			"`onprem-ai-node doctor` on the node to watch the live check",
	}
}

// engineDetectionStatusToProtobuf maps the verdict onto the wire enum.
func engineDetectionStatusToProtobuf(status EngineDetectionStatus) platformv1.InferenceEngineDetectionStatus {
	switch status {
	case EngineDetectionStatusDetected:
		return platformv1.InferenceEngineDetectionStatus_INFERENCE_ENGINE_DETECTION_STATUS_DETECTED
	case EngineDetectionStatusNotDetected:
		return platformv1.InferenceEngineDetectionStatus_INFERENCE_ENGINE_DETECTION_STATUS_NOT_DETECTED
	default:
		return platformv1.InferenceEngineDetectionStatus_INFERENCE_ENGINE_DETECTION_STATUS_UNSPECIFIED
	}
}

// ToProtobuf converts the detection to the wire message.
func (d EngineDetection) ToProtobuf() *platformv1.InferenceEngineDetection {
	message := &platformv1.InferenceEngineDetection{
		EngineName: d.EngineName,
		Status:     engineDetectionStatusToProtobuf(d.Status),
		Version:    d.Version,
		Reason:     d.Reason,
	}
	for _, evidence := range d.ProbeEvidence {
		message.ProbeEvidence = append(message.ProbeEvidence, &platformv1.ProbeEvidence{
			Probe:  evidence.Probe,
			Output: evidence.Output,
			Error:  evidence.Error,
		})
	}
	return message
}

// engineDetectionFromProtobuf reads a wire detection back into the domain
// shape. The node is the only writer; this reader exists for the tests, so
// the wire conversion is proven a round trip — the same shape the hardware
// package's unexported reader keeps.
func engineDetectionFromProtobuf(message *platformv1.InferenceEngineDetection) EngineDetection {
	if message == nil {
		return EngineDetection{}
	}
	status := EngineDetectionStatusUnspecified
	switch message.GetStatus() {
	case platformv1.InferenceEngineDetectionStatus_INFERENCE_ENGINE_DETECTION_STATUS_DETECTED:
		status = EngineDetectionStatusDetected
	case platformv1.InferenceEngineDetectionStatus_INFERENCE_ENGINE_DETECTION_STATUS_NOT_DETECTED:
		status = EngineDetectionStatusNotDetected
	}
	return EngineDetection{
		EngineName:    message.GetEngineName(),
		Status:        status,
		Version:       message.GetVersion(),
		Reason:        message.GetReason(),
		ProbeEvidence: engineDetectionEvidenceFromProtobuf(message),
	}
}

// engineDetectionEvidenceFromProtobuf reads the wire detection's probe
// evidence back into the domain shape.
func engineDetectionEvidenceFromProtobuf(message *platformv1.InferenceEngineDetection) []probeevidence.Evidence {
	var evidence []probeevidence.Evidence
	for _, entry := range message.GetProbeEvidence() {
		evidence = append(evidence, probeevidence.Evidence{
			Probe:  entry.GetProbe(),
			Output: entry.GetOutput(),
			Error:  entry.GetError(),
		})
	}
	return evidence
}

// EngineDisplayName is the engine's operator-facing name — the one spelling
// the doctor's listing and the panel's engine block render.
func EngineDisplayName(engineName string) string {
	switch engineName {
	case "INFERENCE_ENGINE_LLAMA_SERVER":
		return "llama.cpp"
	case "INFERENCE_ENGINE_MLX_LM":
		return "MLX-LM"
	case "INFERENCE_ENGINE_OMLX":
		return "oMLX"
	case "INFERENCE_ENGINE_OLLAMA":
		return "Ollama"
	default:
		return engineName
	}
}

// NotDetectedHeadline reduces a not-detected reason to its headline clause
// for the one-line listings: the adapters' reasons open with "could not
// find the <engine> engine: <what was looked for> — <the next step>" — the
// listing's row already names the engine and the verdict, so the headline
// is what was looked for. The complete reason with its next step stays one
// title or report away.
func NotDetectedHeadline(reason string) string {
	headline := reason
	if cut := strings.Index(headline, "engine: "); cut >= 0 {
		headline = headline[cut+len("engine: "):]
	}
	// The earliest boundary of the sentence's joiners ends the headline, so
	// the next step ("install it and run the doctor") stays out of it. The
	// earliest, not the first in the list: a product name like llama.cpp
	// carries its own period, and a later joiner may sit before it.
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
