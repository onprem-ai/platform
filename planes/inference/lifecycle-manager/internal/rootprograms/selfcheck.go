package rootprograms

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// SelfCheck is what the --self-check flag answers: the one question the version
// already on the machine asks of a new one before replacing itself with it
// (docs/architecture/inference-node-root-program-updates.md, Updating the root
// updater itself). It is a start-up gate, so it does only what starting requires:
// read the configuration file that only root writes, and resolve the download
// service a release would be fetched from.
//
// It reaches nothing on the network and writes nothing at all. A version that
// cannot read its own configuration is not the version to switch to, and the
// refusal names what could not be read instead of leaving the version already
// installed wondering why. The address the configuration came up with comes back,
// so the run can say which service this machine's root pointed it at; it is never
// invented.
func SelfCheck(deps Dependencies) (string, error) {
	return distributionBaseURL(deps)
}

// distributionBaseURL resolves the download service out of the configuration file
// alone. The process environment is deliberately not consulted: this program runs
// as root, and the file is the one place root records where its downloads come
// from, so a second source would be a second place to point root at.
//
// A file that is not there is refused rather than answered with the default
// address: the address in that file is what makes a downloaded release one this
// machine's root chose, so a machine with no configuration file has no such
// choice recorded, and installing from wherever the software happens to default
// to would be root deciding for itself. A file with no such line is the ordinary
// case, and it does mean the default: the file belongs to the operator, and a
// setting they left out is the setting's default, not a missing fact.
// rootConfiguration reads the two facts root's downloads take from the
// configuration file only root writes: where the releases are published, and
// the forward proxy this machine's outbound connections go through. Both come
// from that one file and never from the service, so a compromised service
// account can name neither.
func rootConfiguration(deps Dependencies) (string, *outboundproxy.Proxy, error) {
	values, err := readRootConfigurationFile(deps)
	if err != nil {
		return "", nil, err
	}
	getenv := func(name string) string { return values[name] }
	baseURL, err := config.ResolveDistributionBaseURL(getenv)
	if err != nil {
		return "", nil, err
	}
	proxy, err := config.ResolveOutboundProxy(getenv)
	if err != nil {
		return "", nil, fmt.Errorf("the forward proxy in this inference node's configuration file %s is not usable: %w", deps.Layout.EnvFile, err)
	}
	return baseURL, proxy, nil
}

func distributionBaseURL(deps Dependencies) (string, error) {
	baseURL, _, err := rootConfiguration(deps)
	return baseURL, err
}

func readRootConfigurationFile(deps Dependencies) (map[string]string, error) {
	legacy := ""
	if deps.Layout.LegacyEnvFile != "" {
		legacy = deps.path(deps.Layout.LegacyEnvFile)
	}
	// The older file is read when it is the only one: the same fallback the
	// node's commands make, so the root updater and the node resolve the same
	// download service and proxy out of the same place.
	path, _, err := config.ResolveConfigurationFile(deps.path(deps.Layout.EnvFile), legacy)
	if err != nil {
		return nil, fmt.Errorf("could not reach this inference node's configuration file at %s: %w", deps.Layout.EnvFile, err)
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf(
			"this inference node has no configuration file at %s, so no download service is recorded for its "+
				"root-run programs to be installed from. Install the inference node, or write that file with "+
				"DISTRIBUTION_BASE_URL set to the service this machine downloads from", deps.Layout.EnvFile)
	} else if err != nil {
		return nil, fmt.Errorf("could not reach this inference node's configuration file at %s: %w", deps.Layout.EnvFile, err)
	}
	values, err := config.ReadConfigurationFile(path)
	if err != nil {
		return nil, fmt.Errorf("could not read this inference node's configuration file %s, which names the download service its root-run programs are installed from: %w",
			deps.Layout.EnvFile, err)
	}
	return values, nil
}
