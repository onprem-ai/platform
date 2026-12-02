// The evidence an image pull failure's error report carries
// (contracts/error-codes/known-errors.yaml, model-image-pull-failed): how far
// the pull got, the proxy the Docker daemon pulls through, the free space on
// Docker's data root, and how the pull signed in to the registry. Support
// reads the cause from these keys without asking the customer for more.

package modelimages

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"time"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/knownerrors"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// DaemonFactsReader is the one Docker read the pull evidence needs: GET /info.
type DaemonFactsReader interface {
	DaemonFacts(ctx context.Context) (containers.DaemonFacts, error)
}

// pullEvidenceReadTimeout bounds the GET /info read a failure path makes for
// its evidence: the failure is reported whether or not the daemon answers.
const pullEvidenceReadTimeout = 10 * time.Second

// The context keys that say why an evidence key is absent: an evidence key
// holds a measured fact or is left out, never a placeholder, and the reason it
// is left out is evidence too.
const (
	dockerDiskSpaceNotMeasured = "docker_disk_space_not_measured"
	proxyInUseNotRead          = "proxy_in_use_not_read"
)

// PullFailureEvidence is the evidence of one failed pull of reference, read
// right after the failure: the image reference, the pull progress the
// stream had reached, the proxy the Docker daemon uses, the free space on
// Docker's data root, and how the pull signed in to the registry. Every value
// is redacted. A fact that could not be read leaves its key out and says why
// under its *_not_measured / *_not_read key.
func PullFailureEvidence(ctx context.Context, daemon DaemonFactsReader, reference string, progress PullProgress) map[string]string {
	return pullFailureEvidence(ctx, daemon, reference, progress, statDiskUsage)
}

// statDiskUsageFunc measures one path's volume: statDiskUsage, or a test's
// stand-in.
type statDiskUsageFunc func(path string, stat *syscallStatT) error

func pullFailureEvidence(
	ctx context.Context, daemon DaemonFactsReader, reference string, progress PullProgress,
	statfs statDiskUsageFunc,
) map[string]string {
	evidence := map[string]string{
		knownerrors.ImageReference:    reference,
		knownerrors.ImagePullProgress: pullProgressEvidence(progress),
		knownerrors.RegistrySignIn:    registrySignInEvidence(reference),
	}
	// The read outlives a cancelled caller for its bounded window: the
	// failure is being reported, and its evidence is read once.
	readContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), pullEvidenceReadTimeout)
	defer cancel()
	facts, err := daemon.DaemonFacts(readContext)
	if err != nil {
		reason := "Docker's GET /info failed: " + err.Error()
		evidence[proxyInUseNotRead] = reason
		evidence[dockerDiskSpaceNotMeasured] = reason
	} else {
		if proxy, ok := proxyInUseEvidence(facts); ok {
			evidence[knownerrors.ProxyInUse] = proxy
		} else {
			evidence[proxyInUseNotRead] = proxy
		}
		if space, ok := dockerDiskSpaceEvidence(ctx, facts, statfs); ok {
			evidence[knownerrors.DockerDiskSpace] = space
		} else {
			evidence[dockerDiskSpaceNotMeasured] = space
		}
	}
	for key, value := range evidence {
		evidence[key] = redaction.RedactSensitiveText(value, redaction.DefaultTextLimit)
	}
	return evidence
}

// pullProgressEvidence is how far the pull stream got: layers done of the
// layers Docker announced, and bytes done of the bytes it reported sizes
// for. Docker reports a layer's size only once its download starts, so the
// total says how many layers it covers.
func pullProgressEvidence(progress PullProgress) string {
	if progress.TotalLayers == 0 {
		return "no layer announced: the pull stopped before Docker reported any layer of the image"
	}
	text := fmt.Sprintf("%d of %d layers done; %s of %s downloaded",
		progress.CompletedLayers, progress.TotalLayers,
		formatByteCount(progress.CompletedBytes), formatByteCount(progress.TotalBytes))
	if progress.SizedLayers < progress.TotalLayers {
		text += fmt.Sprintf(" (the total covers the %d of %d layers whose size Docker had reported)",
			progress.SizedLayers, progress.TotalLayers)
	}
	if progress.ExtractingLayers > 0 {
		text += fmt.Sprintf("; %d layers were extracting", progress.ExtractingLayers)
	}
	return text
}

// registrySignInEvidence is how the pull signed in to the image's registry:
// the client's own fact (containers.PullRegistrySignIn), with the registry
// named when the reference names one this node can read.
func registrySignInEvidence(reference string) string {
	registry, err := trustedauthorities.RegistryOf(reference)
	if err != nil {
		return containers.PullRegistrySignIn
	}
	return containers.PullRegistrySignIn + " to " + registry
}

// proxyInUseEvidence is the proxy the Docker daemon pulls through, from GET
// /info, credentials removed. ok is false when the answer carried no proxy
// settings at all; the text then says so.
func proxyInUseEvidence(facts containers.DaemonFacts) (text string, ok bool) {
	if !facts.ProxySettingsReported {
		return "the container runtime's GET /info answer carries no proxy settings (HttpProxy, HttpsProxy, NoProxy)", false
	}
	if facts.HTTPProxy == "" && facts.HTTPSProxy == "" {
		text = "none: the Docker daemon has no proxy configured (GET /info HttpProxy and HttpsProxy are empty)"
		if facts.NoProxy != "" {
			text += "; NoProxy " + facts.NoProxy
		}
		return text, true
	}
	text = "the Docker daemon's proxy (GET /info): HttpsProxy " + proxySettingText(facts.HTTPSProxy) +
		"; HttpProxy " + proxySettingText(facts.HTTPProxy) +
		"; NoProxy " + proxySettingText(facts.NoProxy)
	return text, true
}

// proxySettingText is one proxy setting without its credentials, or "empty":
// a URL keeps its scheme, host and port, its user information removed (and
// said so); a setting that does not parse as a URL goes through the node's
// proxy setting redaction.
func proxySettingText(value string) string {
	if value == "" {
		return "empty"
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return outboundproxy.RedactSetting(value)
	}
	if parsed.User == nil {
		return parsed.String()
	}
	parsed.User = nil
	return parsed.String() + " (credentials removed)"
}

// dockerDiskSpaceEvidence is the free space on Docker's data root: the path
// GET /info names, measured with statfs by this inference node's service.
// ok is false when it could not be measured; the text then says why. The
// installed service runs with ProtectSystem=full: its mount namespace makes
// /usr, /boot and /etc read-only and leaves /var as the host's, so statfs on
// the data root reads the filesystem the daemon writes. A service that cannot
// see the path at all gets the statfs refusal as the reason.
//
// statfs gets its own window of pullEvidenceReadTimeout, the bound GET /info
// has, and like that read it outlives a cancelled caller: a data root on a
// hung network mount (NFS, iSCSI; a likely reason the pull failed) must not
// hold the failure's report forever.
func dockerDiskSpaceEvidence(ctx context.Context, facts containers.DaemonFacts, statfs statDiskUsageFunc) (text string, ok bool) {
	root := facts.DataRootDirectory
	if root == "" {
		return "GET /info named no data root (DockerRootDir: " + facts.DataRootDirectoryAnswer + ")", false
	}
	statContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), pullEvidenceReadTimeout)
	defer cancel()
	stat, err := boundedStatfs(statContext, statfs, root)
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf(
			"statfs on %s (Docker's data root from GET /info) did not answer within %s in the "+
				"inference node's service; the mount may hang (%s)",
			root, pullEvidenceReadTimeout, err.Error()), false
	}
	if err != nil {
		return fmt.Sprintf(
			"statfs on %s (Docker's data root from GET /info) failed in the inference node's service: %s",
			root, err.Error()), false
	}
	availableBytes := int64(stat.Bavail) * int64(stat.Bsize) //nolint:gosec // kernel statfs block counts fit int64; no supported filesystem reports 2^63 blocks
	capacityBytes := int64(stat.Blocks) * int64(stat.Bsize)  //nolint:gosec // as above
	return fmt.Sprintf("%s free of %s on %s (Docker's data root from GET /info, measured with statfs by the inference node's service)",
		formatByteCount(availableBytes), formatByteCount(capacityBytes), root), true
}

// statfsResult is one statfs call's answer, handed back from its goroutine.
type statfsResult struct {
	stat syscallStatT
	err  error
}

// boundedStatfs runs statfs on path and gives up when ctx ends, with ctx's
// error. statfs takes no context, so it runs on a goroutine of its own: on a
// hung mount that goroutine stays blocked in the kernel until the mount
// answers or is torn down (no Go code can interrupt the call), and the
// buffered channel lets it finish and exit then without holding the caller.
func boundedStatfs(ctx context.Context, statfs statDiskUsageFunc, path string) (syscallStatT, error) {
	answered := make(chan statfsResult, 1)
	go func() {
		var result statfsResult
		result.err = statfs(path, &result.stat)
		answered <- result
	}()
	select {
	case result := <-answered:
		return result.stat, result.err
	case <-ctx.Done():
		return syscallStatT{}, ctx.Err()
	}
}

// formatByteCount is a byte count for a person, with the exact count beside
// a rounded one.
func formatByteCount(bytes int64) string {
	const (
		mebibyte = 1 << 20
		gibibyte = 1 << 30
	)
	switch {
	case bytes >= gibibyte:
		return fmt.Sprintf("%.2f GiB (%d bytes)", float64(bytes)/gibibyte, bytes)
	case bytes >= mebibyte:
		return fmt.Sprintf("%.1f MiB (%d bytes)", float64(bytes)/mebibyte, bytes)
	default:
		return fmt.Sprintf("%d bytes", bytes)
	}
}
