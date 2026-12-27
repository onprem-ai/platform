package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// LinuxConfigFile is the inference node's config file on Linux: root's,
// 0600, in a folder of its own (root's, 0755) that the unit and every command
// read.
const LinuxConfigFile = "/etc/onprem-ai/inference-node/config.env"

// LegacyLinuxConfigFile is where earlier releases kept the settings. It is a
// redirect now: the unit still reads it first (the new file wins for every
// name both set), the installer reads its values once to write the new file
// and never changes it, and a command that finds no new file reads this one.
const LegacyLinuxConfigFile = "/etc/onprem-ai/inference-node.env"

// ResolveConfigurationFile is the file a command reads the settings from:
// path when it exists, else legacyPath when only that one exists (usedLegacy),
// else path (a missing file reads as empty). An empty legacyPath has no
// redirect (macOS). A file that cannot be inspected is refused with the path.
func ResolveConfigurationFile(path, legacyPath string) (resolved string, usedLegacy bool, err error) {
	if _, err := os.Stat(path); err == nil {
		return path, false, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, fmt.Errorf("could not look for this inference node's configuration file %s: %w", path, err)
	}
	if legacyPath == "" {
		return path, false, nil
	}
	if _, err := os.Stat(legacyPath); err == nil {
		return legacyPath, true, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", false, fmt.Errorf("could not look for this inference node's configuration file %s: %w", legacyPath, err)
	}
	return path, false, nil
}

// legacyFallbackWarning is the warning a command prints when it read the
// older file because the new one does not exist.
func legacyFallbackWarning(path, legacyPath string) string {
	return fmt.Sprintf("Warning: this inference node's settings are read from the older file %s because %s does not exist. "+
		"Move the settings: sudo install -D -m 0600 %s %s; the older file keeps working until then.",
		legacyPath, path, legacyPath, path)
}

// ReadConfigurationFile reads an inference node's configuration file: the
// first value of every KEY=value line. Comment lines never match, and
// everything after the first '=' is the value. A missing file reads as
// empty with no error; any other read failure is returned with the path.
func ReadConfigurationFile(path string) (map[string]string, error) {
	values := map[string]string{}
	content, err := os.ReadFile(path) //nolint:gosec // the installed node's own configuration file, named by the installation layout
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return values, nil
		}
		return values, err
	}
	for _, line := range strings.Split(string(content), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		if _, seen := values[key]; !seen {
			values[key] = value
		}
	}
	return values, nil
}

// withConfigurationFile is getenv backed by the installed node's
// configuration file: a value set in the process environment wins, and a
// name the environment leaves blank falls back to the file. The service
// gets the file through its service manager; an operator's command line
// does not, and without this fallback a root command would resolve the
// default data directory instead of the installed node's. A missing file
// means no fallback. A file that exists but cannot be read is refused with
// the path and the next step, never silently skipped: the command would
// otherwise inspect or change a different node's state.
//
// The proxy variables are the exception: while the file exists they come from
// the file alone, set there or not, and proxySource says so. The service reads
// nothing else, so a command that took the shell's proxy would test, or join
// through, a route the inference node does not take.
func withConfigurationFile(path string, getenv func(string) string) (lookup func(string) string, proxySource outboundproxy.Source, err error) {
	values, err := ReadConfigurationFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrPermission) {
			return nil, proxySource, fmt.Errorf(
				"this inference node's configuration file %s cannot be read by this user (%v); "+
					"run the command with sudo", path, err)
		}
		return nil, proxySource, fmt.Errorf("could not read this inference node's configuration file %s: %w", path, err)
	}
	proxySource = outboundproxy.ConfigurationFile
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		proxySource = outboundproxy.Shell
	}
	return func(name string) string {
		if value := getenv(name); strings.TrimSpace(value) != "" &&
			(proxySource == outboundproxy.Shell || !isProxyVariable(name)) {
			return value
		}
		return values[name]
	}, proxySource, nil
}

// WithConfigurationFileOrLegacy is withConfigurationFile over the file
// ResolveConfigurationFile finds: path, or legacyPath when only that exists. The
// warning is not empty when the older file was read; the caller shows it.
func WithConfigurationFileOrLegacy(
	path, legacyPath string, getenv func(string) string,
) (lookup func(string) string, proxySource outboundproxy.Source, warning string, err error) {
	resolved, usedLegacy, err := ResolveConfigurationFile(path, legacyPath)
	if err != nil {
		return nil, proxySource, "", err
	}
	lookup, proxySource, err = withConfigurationFile(resolved, getenv)
	if err != nil {
		return nil, proxySource, "", err
	}
	if usedLegacy {
		warning = legacyFallbackWarning(path, legacyPath)
	}
	return lookup, proxySource, warning, nil
}
