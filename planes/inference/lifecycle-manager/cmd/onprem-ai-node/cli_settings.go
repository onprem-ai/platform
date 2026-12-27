package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// loadCLISettings is the configuration every operator command runs with:
// the process environment, falling back to the installed node's
// configuration file. The service gets that file from its service manager;
// a command typed at a shell does not, and without the fallback a root
// command would open the default data directory's database instead of the
// installed node's. `onprem-ai-node run` keeps reading its environment alone: the
// service manager (or the development launcher) is its one source. The proxy
// variables come from the file alone while it exists (withConfigurationFile).
func loadCLISettings() (config.Settings, error) {
	return loadCLISettingsFrom(runtime.GOOS, "", os.Getenv, os.Stderr)
}

// loadCLISettingsFrom is loadCLISettings over an explicit platform, a
// filesystem root the layout's paths are joined under (empty means "/"),
// getenv, and where the warning goes when only the older config file
// exists (config.legacyFallbackWarning, naming the new path); the tests
// replace all four.
func loadCLISettingsFrom(goos, fsRoot string, getenv func(string) string, warnings io.Writer) (config.Settings, error) {
	layout, err := installer.LayoutFor(goos)
	if err != nil {
		// No installation layout exists on this operating system, so there
		// is no configuration file to fall back to.
		return config.LoadWithProxyFrom(getenv, outboundproxy.Shell)
	}
	legacy := ""
	if layout.LegacyEnvFile != "" {
		legacy = fsRoot + layout.LegacyEnvFile
	}
	withFile, proxySource, warning, err := config.WithConfigurationFileOrLegacy(fsRoot+layout.EnvFile, legacy, getenv)
	if err != nil {
		return config.Settings{}, settingsNotUsable(err)
	}
	if warning != "" {
		_, _ = fmt.Fprintln(warnings, warning)
	}
	settings, err := config.LoadWithProxyFrom(withFile, proxySource)
	if err != nil {
		return settings, settingsNotUsable(err)
	}
	return settings, nil
}

// settingsNotUsable is a command's answer when it cannot read the inference
// node's settings, before it does anything.
func settingsNotUsable(err error) error {
	return errors.New(operatormessage.Message{
		What:  "Nothing was changed: this inference node's settings cannot be used.",
		Cause: strings.Split(err.Error(), "\n"),
		Fix: []string{
			"See every mistake in the configuration file: sudo onprem-ai-node config check",
			"Correct the file, then run this command again",
		},
	}.String())
}
