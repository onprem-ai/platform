// The outbound proxy as the install and connect commands take it and say it.
// It is given only in the usual variables (HTTPS_PROXY, HTTP_PROXY, NO_PROXY,
// ALL_PROXY): a first install reads the shell's and saves them in the
// configuration file; from then on the file is the only place, for the service
// and for every command (config.withConfigurationFile).
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/enginesetup"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// sayOutboundProxy prints the proxy an install uses and where it came from,
// also when there is none.
func sayOutboundProxy(stdout, stderr io.Writer, proxy *outboundproxy.Proxy, layout installer.Layout) {
	from := "from " + layout.EnvFile
	if proxy.Source() == outboundproxy.Shell {
		from = "from your shell, saved in " + layout.EnvFile
	}
	switch {
	case !proxy.InUse():
		_, _ = fmt.Fprintf(stdout, "==> Outbound proxy: none, every connection goes directly (HTTPS_PROXY is not set in %s)\n",
			proxySourceName(proxy.Source(), layout))
	case proxy.NoProxy() != "":
		_, _ = fmt.Fprintf(stdout, "==> Outbound proxy: %s, not for %s (%s)\n", proxy.Address(), proxy.NoProxy(), from)
	default:
		_, _ = fmt.Fprintf(stdout, "==> Outbound proxy: %s (%s)\n", proxy.Address(), from)
	}
	if proxy.OnlyHTTPProxySet() {
		_, _ = fmt.Fprintf(stderr, "Warning: HTTP_PROXY is set in %s and HTTPS_PROXY is not. The inference node connects with HTTPS, "+
			"so its connections do not go through that proxy. If they must, set HTTPS_PROXY too.\n",
			proxySourceName(proxy.Source(), layout))
	}
}

func proxySourceName(source outboundproxy.Source, layout installer.Layout) string {
	if source == outboundproxy.Shell {
		return "your shell"
	}
	return layout.EnvFile
}

// sayIgnoredShellProxy says that the shell names another proxy than the
// configuration file, which one counts, and how to change it.
func sayIgnoredShellProxy(stdout io.Writer, configured *outboundproxy.Proxy, getenv func(string) string, layout installer.Layout) {
	if configured.Source() == outboundproxy.Shell {
		return
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	named := "The proxy variables in your shell are"
	shell, err := config.ResolveOutboundProxyFrom(outboundproxy.Shell, getenv)
	if err == nil {
		if !shell.InUse() || shell.Same(configured) {
			return
		}
		named = "The proxy in your shell, " + shell.Address() + ", is"
	}
	kept := "none"
	if configured.InUse() {
		kept = configured.Address()
	}
	_, _ = fmt.Fprintf(stdout, "==> %s not used: this inference node keeps the proxy saved in %s (%s).\n"+
		"    To change it, edit HTTPS_PROXY and NO_PROXY in that file, then run %s\n",
		named, layout.EnvFile, kept, operatormessage.ConfigApplyCommand)
}

// checkEngineProxy compares the container engine's own proxy with the one a
// first install uses: the engine downloads the images itself. An engine
// without one stops the install; another one can work, so it is only said. On
// an installed node the engine's images came through its setting before, and an
// engine that does not answer has its own messages, so both ask nothing here.
func checkEngineProxy(ctx context.Context, stdout io.Writer, install *installer.Installer, layout installer.Layout,
	proxy *outboundproxy.Proxy, facts func(context.Context, string) (containers.DaemonFacts, error)) error {
	if layout.OS != "linux" || !proxy.InUse() || proxy.Source() != outboundproxy.Shell {
		return nil
	}
	engine, err := install.ContainerEngine()
	if err != nil {
		return err
	}
	if facts == nil {
		facts = engineFactsOf
	}
	answer, err := facts(ctx, engine.Socket())
	if err != nil || !answer.ProxySettingsReported {
		return nil //nolint:nilerr // an engine that does not answer is reported by the install step that needs it
	}
	own := enginesetup.Engine{Podman: engine == config.EnginePodman, HTTPSProxy: answer.HTTPSProxy, HTTPProxy: answer.HTTPProxy}
	switch enginesetup.CompareProxy(own, proxy.HTTPSProxySetting()) {
	case enginesetup.ProxyMissing:
		message := enginesetup.MissingProxy(own, proxy.HTTPSProxySetting(), proxy.NoProxy(), "install")
		return &installer.Failure{
			Code:     "engine-has-no-proxy",
			Message:  operatormessage.Message{What: message.What, Cause: message.Cause, Fix: message.Fix}.String(),
			Expected: true,
		}
	case enginesetup.ProxyDiffers:
		_, _ = fmt.Fprintf(stdout, "==> %s\n", enginesetup.DifferentProxy(own, proxy.HTTPSProxySetting(), "install"))
	case enginesetup.ProxyAgrees:
	}
	return nil
}

// engineFactsTimeout is how long the install waits for the engine to say what
// proxy it has: it answers in milliseconds, or it is not running.
const engineFactsTimeout = 5 * time.Second

// engineFactsOf asks the real engine on socket.
func engineFactsOf(ctx context.Context, socket string) (containers.DaemonFacts, error) {
	client, err := containers.Dial(socket, engineFactsTimeout)
	if err != nil {
		return containers.DaemonFacts{}, err
	}
	defer client.Close()
	return client.DaemonFacts(ctx)
}
