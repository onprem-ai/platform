package hardware

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// operationTimeout bounds every provider probe, discovery, and sample.
const operationTimeout = 5 * time.Second

// Provider is one hardware provider.
// Probe returns the full detection
// (docs/architecture/hardware-detection.md): the provider's chain — a sequence of gates where each
// gate's failure marks every downstream capability not_checked — answered
// as one ProviderDetection rather than the old binary result.
type Provider interface {
	ProviderName() string
	Probe(ctx context.Context) ProviderDetection
	Discover(ctx context.Context, detection ProviderDetection) ([]domain.ComputeDeviceObservation, error)
	Sample(ctx context.Context, detection ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error)
	Close(ctx context.Context) error
}

// identityResolver resolves provider observations to identity-stable devices.
type identityResolver func(ctx context.Context, observations []domain.ComputeDeviceObservation) ([]domain.ComputeDevice, error)

// Registry probes every provider, discovers devices through the usable
// ones, resolves identities once, and samples telemetry.
type Registry struct {
	providers         []Provider
	resolveIdentities identityResolver
	log               *slog.Logger

	// initializeMu serializes Initialize, so two concurrent callers never
	// both probe the providers: the second waits and reads the first's
	// result. It is separate from mu, which guards the state the reads
	// take and is never held across a probe.
	initializeMu sync.Mutex
	mu           sync.Mutex
	detections   map[string]ProviderDetection
	devices      []domain.ComputeDevice
	// initialized is the one record that this registry has probed and
	// discovered: every caller — the composition root directly, or the
	// telemetry collector over it — reads this fact here, never a copy.
	initialized bool
}

// NewRegistry creates the registry over the given providers; the composition
// root decides which providers exist — the platform gate instantiates only
// the providers this node's platform can host.
func NewRegistry(resolveIdentities identityResolver, logger *slog.Logger, providers ...Provider) *Registry {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	return &Registry{
		providers:         providers,
		resolveIdentities: resolveIdentities,
		log:               logger,
		detections:        map[string]ProviderDetection{},
	}
}

// Devices are the identity-resolved devices from the last initialization.
func (r *Registry) Devices() []domain.ComputeDevice {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]domain.ComputeDevice(nil), r.devices...)
}

// DetectionOf is one provider's full detection from the last
// initialization; false when no such provider was probed. The per-PID GPU
// process seam samples through a provider beside the telemetry loop and
// needs the same detection the registry's own sampling reads.
func (r *Registry) DetectionOf(providerName string) (ProviderDetection, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	detection, probed := r.detections[providerName]
	return detection, probed
}

// Detections are every provider's full detections from the last
// initialization, in the registry's provider order — the composition root's
// one source for NodeHello's provider_detections and the doctor's listing.
func (r *Registry) Detections() []ProviderDetection {
	r.mu.Lock()
	defer r.mu.Unlock()
	detections := make([]ProviderDetection, 0, len(r.providers))
	for _, provider := range r.providers {
		if detection, probed := r.detections[provider.ProviderName()]; probed {
			detections = append(detections, detection)
		}
	}
	return detections
}

// Initialize probes every provider in parallel and discovers devices through
// the usable ones, resolving identities exactly once. It is idempotent: once
// a call has succeeded, every later call answers the devices it resolved
// without probing again (a failed call leaves the registry uninitialized, so
// the next call probes afresh).
func (r *Registry) Initialize(ctx context.Context) ([]domain.ComputeDevice, error) {
	r.initializeMu.Lock()
	defer r.initializeMu.Unlock()
	if devices, initialized := r.initializedDevices(); initialized {
		return devices, nil
	}
	type probeOutcome struct {
		provider  Provider
		detection ProviderDetection
	}
	outcomes := make([]probeOutcome, len(r.providers))
	var waitGroup sync.WaitGroup
	for index, provider := range r.providers {
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			detection := r.runWithTimeout(provider.ProviderName(), func(ctx context.Context) ProviderDetection {
				return provider.Probe(ctx)
			})
			outcomes[index] = probeOutcome{provider: provider, detection: detection}
		}()
	}
	waitGroup.Wait()
	for _, outcome := range outcomes {
		r.logStartup(outcome.provider.ProviderName(), outcome.detection)
	}

	detections := map[string]ProviderDetection{}
	for _, outcome := range outcomes {
		detections[outcome.provider.ProviderName()] = outcome.detection
	}

	// Discovery through the usable providers only — the ones whose driver
	// gate passed, so a backend exists to enumerate through.
	type discoveryOutcome struct {
		observations []domain.ComputeDeviceObservation
		err          error
	}
	discoveries := make([]discoveryOutcome, len(r.providers))
	waitGroup = sync.WaitGroup{}
	for index, provider := range r.providers {
		if !detections[provider.ProviderName()].Usable() {
			continue
		}
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			observations, err := r.runDiscoveryWithTimeout(provider, detections[provider.ProviderName()])
			if err != nil {
				r.log.Error("Hardware discovery failed", "provider", provider.ProviderName(), "error", err.Error())
			}
			discoveries[index] = discoveryOutcome{observations: observations, err: err}
		}()
	}
	waitGroup.Wait()

	var observations []domain.ComputeDeviceObservation
	for index, provider := range r.providers {
		if !detections[provider.ProviderName()].Usable() {
			continue
		}
		observations = append(observations, discoveries[index].observations...)
	}

	devices, err := r.resolveIdentities(ctx, observations)
	if err != nil {
		return nil, err
	}
	if len(devices) != len(observations) {
		return nil, fmt.Errorf("Compute-device identity resolver changed the device count") //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
	}
	identities := map[string]bool{}
	for _, device := range devices {
		if identities[device.ComputeDeviceID] {
			return nil, fmt.Errorf("Duplicate compute-device identity: %s", device.ComputeDeviceID) //nolint:staticcheck // deliberately capitalized operator-facing wording, pinned by tests
		}
		identities[device.ComputeDeviceID] = true
	}

	r.mu.Lock()
	r.detections = detections
	r.devices = devices
	r.initialized = true
	r.mu.Unlock()
	return append([]domain.ComputeDevice(nil), devices...), nil
}

// Initialized reports whether a call to Initialize has succeeded.
func (r *Registry) Initialized() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.initialized
}

// initializedDevices answers the resolved devices once Initialize has
// succeeded, and whether it has.
func (r *Registry) initializedDevices() ([]domain.ComputeDevice, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.initialized {
		return nil, false
	}
	return append([]domain.ComputeDevice(nil), r.devices...), true
}

// Sample collects one telemetry round from every usable provider in
// parallel; a provider that fails contributes nothing.
func (r *Registry) Sample(ctx context.Context) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	r.mu.Lock()
	detections := r.detections
	r.mu.Unlock()

	type sampleOutcome struct {
		devices   []domain.ComputeDeviceObservation
		telemetry []domain.ComputeDeviceTelemetry
		err       error
	}
	outcomes := make([]sampleOutcome, len(r.providers))
	var waitGroup sync.WaitGroup
	for index, provider := range r.providers {
		detection := detections[provider.ProviderName()]
		if !detection.Usable() {
			continue
		}
		waitGroup.Add(1)
		go func() {
			defer waitGroup.Done()
			ctxWithTimeout, cancel := context.WithTimeout(ctx, operationTimeout)
			defer cancel()
			devices, telemetry, err := provider.Sample(ctxWithTimeout, detection)
			if err != nil {
				r.log.Error("Hardware sampling failed", "provider", provider.ProviderName(), "error", err.Error())
			}
			outcomes[index] = sampleOutcome{devices: devices, telemetry: telemetry, err: err}
		}()
	}
	waitGroup.Wait()

	var devices []domain.ComputeDeviceObservation
	var telemetry []domain.ComputeDeviceTelemetry
	for _, outcome := range outcomes {
		if outcome.err != nil {
			continue
		}
		devices = append(devices, outcome.devices...)
		telemetry = append(telemetry, outcome.telemetry...)
	}
	return devices, telemetry, nil
}

// Close closes every provider; one provider's failure does not stop the rest.
func (r *Registry) Close(ctx context.Context) error {
	var closeErrors []error
	for _, provider := range r.providers {
		if err := provider.Close(ctx); err != nil {
			closeErrors = append(closeErrors, err)
		}
	}
	if len(closeErrors) > 0 {
		return fmt.Errorf("closing the hardware providers failed: %v", closeErrors)
	}
	return nil
}

// TimedOutDetection is the detection recorded when a provider's chain
// never came back inside its timeout: no verdict at all, every capability
// not_checked naming the blocker, so "the detection could not complete"
// never masquerades as a hardware fact. One implementation, shared by the
// registry's own timeout wrapper and every seam that probes a provider on
// its own.
func TimedOutDetection(providerName, reason string) ProviderDetection {
	capabilities := make([]ProviderCapability, 0, len(UniversalCapabilityNames))
	for _, name := range UniversalCapabilityNames {
		capabilities = append(capabilities, ProviderCapability{
			Name:   name,
			Status: CapabilityStatusNotChecked,
			Reason: "not checked: the " + providerName + " detection did not complete (" + reason +
				"); this is a defect in this node's software or a wedged driver stack, not a hardware fact",
		})
	}
	return ProviderDetection{
		ProviderName: providerName,
		Overall:      DetectionStatusUnspecified,
		Capabilities: capabilities,
	}
}

func (r *Registry) runWithTimeout(name string, probe func(context.Context) ProviderDetection) ProviderDetection {
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()
	finished := make(chan ProviderDetection, 1)
	go func() { finished <- probe(ctx) }()
	select {
	case detection := <-finished:
		return detection
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			return TimedOutDetection(name, "exceeded 5 seconds")
		}
		return TimedOutDetection(name, ctx.Err().Error())
	}
}

func (r *Registry) runDiscoveryWithTimeout(provider Provider, detection ProviderDetection) ([]domain.ComputeDeviceObservation, error) {
	ctx, cancel := context.WithTimeout(context.Background(), operationTimeout)
	defer cancel()
	finished := make(chan struct{})
	var observations []domain.ComputeDeviceObservation
	var err error
	go func() {
		defer close(finished)
		observations, err = provider.Discover(ctx, detection)
	}()
	select {
	case <-finished:
		return observations, err
	case <-ctx.Done():
		if ctx.Err() == context.DeadlineExceeded {
			return nil, fmt.Errorf("Provider probe exceeded 5 seconds")
		}
		return nil, ctx.Err()
	}
}

// logStartup reports every provider that is not fully capable: a partially
// capable provider is a warning (something the operator may fix), anything
// without hardware is information, and a chain that never completed is a
// warning about a defect rather than a hardware fact.
func (r *Registry) logStartup(name string, detection ProviderDetection) {
	switch detection.Overall {
	case DetectionStatusFullyCapable:
		return
	case DetectionStatusNotPresent:
		r.log.Log(context.Background(), slog.LevelInfo,
			"Hardware provider is not active",
			"provider", name, "detection", string(detection.Overall),
			"detail", DetectionHeadline(detection))
	default:
		r.log.Log(context.Background(), slog.LevelWarn,
			"Hardware provider is not fully capable",
			"provider", name, "detection", string(detection.Overall),
			"detail", DetectionHeadline(detection))
	}
}

// DetectionHeadline is the first actionable capability reason — the one
// line an operator reading a log entry can act on: an unavailable
// capability's reason first, then any reason at all.
func DetectionHeadline(detection ProviderDetection) string {
	for _, capability := range detection.Capabilities {
		if capability.Status == CapabilityStatusUnavailable && capability.Reason != "" {
			return capability.Reason
		}
	}
	for _, capability := range detection.Capabilities {
		if capability.Reason != "" {
			return capability.Reason
		}
	}
	return ""
}
