// The platform gate, the outermost gate of
// docs/architecture/hardware-detection.md: the platform determines which
// providers are even possible; a provider the platform cannot host is never
// instantiated and reports only its not-applicable verdict, and the
// not-applicable listing with its platform reason is what `onprem-ai-node doctor`
// shows, so an operator asking "why don't I see Apple Metal on Linux?"
// gets the answer before asking.

package hardware

import (
	"context"
	"runtime"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/domain"
)

// PlatformName is the operating-system platform the provider gate decides
// on, the one vocabulary for macOS, Linux, and Windows.
type PlatformName string

// The platforms a provider can exist on.
const (
	PlatformMacOS   PlatformName = "macos"
	PlatformLinux   PlatformName = "linux"
	PlatformWindows PlatformName = "windows"
)

// CurrentPlatform is the platform this process runs on; every platform the
// node builds for maps to its name and everything else is honest about
// being unknown.
func CurrentPlatform() PlatformName {
	switch runtime.GOOS {
	case "darwin":
		return PlatformMacOS
	case "linux":
		return PlatformLinux
	case "windows":
		return PlatformWindows
	default:
		return PlatformName(runtime.GOOS)
	}
}

// providerPlatforms is the applicability table, the platform
// gate: macOS hosts Apple Metal and the eGPU vendors; Linux hosts NVIDIA,
// AMD, and Intel; Windows hosts NVIDIA and AMD. Apple Metal is Apple's
// own API and exists only on Macs; Intel's iGPU stack is Linux-only in
// this platform's support matrix.
var providerPlatforms = map[string][]PlatformName{
	"nvidia":      {PlatformLinux, PlatformMacOS, PlatformWindows},
	"amd":         {PlatformLinux, PlatformMacOS, PlatformWindows},
	"intel":       {PlatformLinux},
	"apple-metal": {PlatformMacOS},
}

// ProviderApplicableOn says whether one provider can exist on a platform.
func ProviderApplicableOn(providerName string, platform PlatformName) bool {
	for _, candidate := range providerPlatforms[providerName] {
		if candidate == platform {
			return true
		}
	}
	return false
}

// NotApplicableProvider is one known provider this platform cannot host:
// the doctor's listing, never an instantiated provider.
type NotApplicableProvider struct {
	// Name is the provider's canonical name.
	Name string
	// Reason is the platform reason, operator-facing and complete.
	Reason string
	// ShortReason is the reason's headline form ("macOS only"), what the
	// doctor's one-line listing shows.
	ShortReason string
}

// NotApplicableProviders is every known provider the given platform cannot
// host, with its platform reason — the doctor's not-applicable listing,
// in the known-providers' display order.
func NotApplicableProviders(platform PlatformName) []NotApplicableProvider {
	var listing []NotApplicableProvider
	for _, name := range KnownProviderNames() {
		if ProviderApplicableOn(name, platform) {
			continue
		}
		listing = append(listing, NotApplicableProvider{
			Name:        name,
			Reason:      notApplicableReason(name, platform),
			ShortReason: notApplicableShortReason(name),
		})
	}
	return listing
}

// notApplicableReason is the platform reason for one provider on one
// platform, in operator terms.
func notApplicableReason(providerName string, platform PlatformName) string {
	switch providerName {
	case "apple-metal":
		return "Apple Metal applies on macOS only (Apple GPUs exist only in Macs), and this " +
			"machine runs " + platform.DisplayName()
	case "intel":
		return "Intel GPU detection applies on Linux only in this platform's support matrix; " +
			"this machine runs " + platform.DisplayName()
	default:
		return providerName + " does not apply on " + platform.DisplayName() + " in this " +
			"platform's support matrix"
	}
}

// DisplayName is the platform's operator-facing name.
func (p PlatformName) DisplayName() string {
	switch p {
	case PlatformMacOS:
		return "macOS"
	case PlatformLinux:
		return "Linux"
	case PlatformWindows:
		return "Windows"
	default:
		return string(p)
	}
}

// knownProviderNames is the known-providers list in the doctor's display
// order (Apple Metal, Intel, NVIDIA, AMD).
var knownProviderNames = []string{"apple-metal", "intel", "nvidia", "amd"}

// KnownProviderNames is every provider this node knows about, applicable
// or not, in the doctor's display order.
func KnownProviderNames() []string {
	return append([]string(nil), knownProviderNames...)
}

// notApplicableShortReason is the headline form of the platform reason.
func notApplicableShortReason(providerName string) string {
	switch providerName {
	case "apple-metal":
		return "macOS only"
	case "intel":
		return "Linux only"
	default:
		return "not available on this platform"
	}
}

// notApplicableProvider is one known provider this platform cannot host,
// reporting through the registry like every provider: its detection carries
// the not-applicable verdict with the platform reason, so the row set is
// identical on every machine and only the verdicts differ, and an operator
// reading "no Apple Metal here" also reads why.
type notApplicableProvider struct {
	name   string
	reason string
}

// NewNotApplicableProvider builds the stub for one skipped provider.
func NewNotApplicableProvider(name, reason string) Provider {
	return &notApplicableProvider{name: name, reason: reason}
}

// NotApplicableProviderStubs is every known provider the given platform
// cannot host, as registry providers reporting their not-applicable
// verdicts, in the known-providers' display order.
func NotApplicableProviderStubs(platform PlatformName) []Provider {
	var stubs []Provider
	for _, skipped := range NotApplicableProviders(platform) {
		stubs = append(stubs, NewNotApplicableProvider(skipped.Name, skipped.Reason))
	}
	return stubs
}

func (p *notApplicableProvider) ProviderName() string { return p.name }

func (p *notApplicableProvider) Probe(context.Context) ProviderDetection {
	return ProviderDetection{
		ProviderName:        p.name,
		Overall:             DetectionStatusNotApplicableOnPlatform,
		NotApplicableReason: p.reason,
	}
}

func (p *notApplicableProvider) Discover(context.Context, ProviderDetection) ([]domain.ComputeDeviceObservation, error) {
	return nil, nil
}

func (p *notApplicableProvider) Sample(context.Context, ProviderDetection) ([]domain.ComputeDeviceObservation, []domain.ComputeDeviceTelemetry, error) {
	return nil, nil, nil
}

func (p *notApplicableProvider) Close(context.Context) error { return nil }
