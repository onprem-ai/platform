package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

func lookupOf(values map[string]string) func(string) string {
	return func(name string) string { return values[name] }
}

// TestEveryUsualSpellingOfTheProxyVariablesIsAccepted: HTTPS_PROXY, HTTP_PROXY,
// NO_PROXY and ALL_PROXY, upper and lower case, in the file or the environment.
func TestEveryUsualSpellingOfTheProxyVariablesIsAccepted(t *testing.T) {
	for _, spelling := range []string{"HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		for _, noProxy := range []string{"NO_PROXY", "no_proxy"} {
			proxy, err := ResolveOutboundProxy(lookupOf(map[string]string{
				spelling: "http://10.0.0.9:3128",
				noProxy:  "10.0.0.1",
			}))
			if err != nil {
				t.Fatalf("%s with %s: %v", spelling, noProxy, err)
			}
			if !proxy.InUse() || proxy.Address() != "http://10.0.0.9:3128" || proxy.NoProxy() != "10.0.0.1" {
				t.Fatalf("%s with %s: proxy = %q, no-proxy %q", spelling, noProxy, proxy.Address(), proxy.NoProxy())
			}
		}
	}
	for _, spelling := range []string{"HTTP_PROXY", "http_proxy"} {
		proxy, err := ResolveOutboundProxy(lookupOf(map[string]string{spelling: "http://10.0.0.9:3128"}))
		if err != nil {
			t.Fatalf("%s: %v", spelling, err)
		}
		if proxy.InUse() {
			t.Fatalf("%s alone must not route the node's HTTPS connections", spelling)
		}
	}
}

func TestHTTPSProxyWinsOverAllProxyAndTheSameValueInTwoSpellingsIsOne(t *testing.T) {
	proxy, err := ResolveOutboundProxy(lookupOf(map[string]string{
		"HTTPS_PROXY": "http://10.0.0.9:3128",
		"https_proxy": "http://10.0.0.9:3128",
		"ALL_PROXY":   "http://10.0.0.7:3128",
	}))
	if err != nil || proxy.Address() != "http://10.0.0.9:3128" {
		t.Fatalf("proxy = %v, %v; want HTTPS_PROXY's address", proxy, err)
	}
}

// TestTwoSpellingsWithDifferentValuesAreAConfigurationErrorNamingBoth.
func TestTwoSpellingsWithDifferentValuesAreAConfigurationErrorNamingBoth(t *testing.T) {
	for _, variable := range []string{"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "ALL_PROXY"} {
		lower := strings.ToLower(variable)
		first, second := "http://proxyuser:___probe___secret@10.0.0.9:3128", "http://10.0.0.8:3128"
		if variable == "NO_PROXY" {
			first, second = "10.0.0.1", ".corp.example"
		}
		_, err := ResolveOutboundProxy(lookupOf(map[string]string{variable: first, lower: second}))
		if err == nil {
			t.Fatalf("%s and %s with different values must be refused", variable, lower)
		}
		message := err.Error()
		for _, want := range []string{variable, lower, "Cause:", "Fix:", "/etc/onprem-ai/inference-node/config.env",
			"sudo systemctl restart onprem-ai-inference-node"} {
			if !strings.Contains(message, want) {
				t.Fatalf("%s: the refusal lacks %q:\n%s", variable, want, message)
			}
		}
		if strings.Contains(message, "___probe___secret") {
			t.Fatalf("%s: the refusal printed the proxy password:\n%s", variable, message)
		}
	}
}

func TestASocksAllProxyIsRefusedWithTheReason(t *testing.T) {
	for _, value := range []string{"socks5://proxyuser:___probe___secret@10.0.0.9:1080", "socks5h://10.0.0.9:1080", "socks4://10.0.0.9:1080"} {
		for _, spelling := range []string{"ALL_PROXY", "all_proxy"} {
			_, err := ResolveOutboundProxy(lookupOf(map[string]string{spelling: value}))
			if err == nil {
				t.Fatalf("%s=%s must be refused", spelling, value)
			}
			message := err.Error()
			if !strings.Contains(message, "ALL_PROXY") || !strings.Contains(message, "SOCKS") ||
				!strings.Contains(message, "Cause: nothing in the inference node speaks SOCKS") || !strings.Contains(message, "Fix:") {
				t.Fatalf("the refusal must name the setting and say why:\n%s", message)
			}
			if strings.Contains(message, "___probe___secret") {
				t.Fatalf("the refusal printed the proxy password:\n%s", message)
			}
		}
	}
}

// A SOCKS ALL_PROXY is refused even while HTTPS_PROXY wins over it.
func TestASocksAllProxyBesideAnHTTPSProxyIsStillRefused(t *testing.T) {
	_, err := ResolveOutboundProxy(lookupOf(map[string]string{
		"HTTPS_PROXY": "http://10.0.0.9:3128",
		"ALL_PROXY":   "socks5://10.0.0.9:1080",
	}))
	if err == nil || !strings.Contains(err.Error(), "ALL_PROXY") {
		t.Fatalf("error = %v, want ALL_PROXY refused", err)
	}
}

func TestLoadReadsTheProxyFromAnySpelling(t *testing.T) {
	settings, err := Load(lookupOf(map[string]string{"all_proxy": "10.0.0.9:3128", "no_proxy": ".corp.example"}))
	if err != nil {
		t.Fatal(err)
	}
	if settings.OutboundProxy.Address() != "http://10.0.0.9:3128" || settings.OutboundProxy.NoProxy() != ".corp.example" {
		t.Fatalf("proxy = %q, %q", settings.OutboundProxy.Address(), settings.OutboundProxy.NoProxy())
	}
}

// TestOneProxyInTwoWordingsIsOneValue: a trailing slash, the default scheme and
// port, letter case and the order of NO_PROXY make no second value.
func TestOneProxyInTwoWordingsIsOneValue(t *testing.T) {
	for _, pair := range [][2]string{
		{"http://proxy.example:80", "http://proxy.example:80/"},
		{"http://proxy.example:80", "http://proxy.example"},
		{"proxy.example:3128", "http://PROXY.example:3128"},
	} {
		proxy, err := ResolveOutboundProxy(lookupOf(map[string]string{
			"HTTPS_PROXY": pair[0], "https_proxy": pair[1],
			"NO_PROXY": "10.0.0.1, .corp.example", "no_proxy": ".CORP.example,10.0.0.1,",
		}))
		if err != nil || !proxy.InUse() {
			t.Fatalf("%v: %v, %v", pair, proxy, err)
		}
	}
	for _, pair := range [][2]string{
		{"http://proxy.example:80", "http://proxy.example:3128"},
		{"http://a:___probe___@proxy.example", "http://proxy.example"},
	} {
		if _, err := ResolveOutboundProxy(lookupOf(map[string]string{"HTTPS_PROXY": pair[0], "https_proxy": pair[1]})); err == nil {
			t.Fatalf("%v: two different proxies must be refused", pair)
		}
	}
}

// TestTheFilesProxyIsTheOnlyOneWhileTheFileExists: the service reads the file
// alone, so no command mixes the shell's proxy into it. Without the file the
// shell's variables count, and a refusal names the shell.
func TestTheFilesProxyIsTheOnlyOneWhileTheFileExists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.env")
	shell := lookupOf(map[string]string{"HTTPS_PROXY": "http://10.0.0.8:3128", "https_proxy": "http://10.0.0.7:3128", "NO_PROXY": "10.0.0.1"})
	for content, address := range map[string]string{"https_proxy=http://10.0.0.9:3128\n": "http://10.0.0.9:3128", "": ""} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		lookup, source, err := withConfigurationFile(path, shell)
		if err != nil {
			t.Fatal(err)
		}
		settings, err := LoadWithProxyFrom(lookup, source)
		if err != nil {
			t.Fatal(err)
		}
		if settings.OutboundProxy.Address() != address || settings.OutboundProxy.NoProxy() != "" ||
			settings.OutboundProxy.Source() != outboundproxy.ConfigurationFile {
			t.Fatalf("with %q: proxy = %q, not for %q", content, settings.OutboundProxy.Address(), settings.OutboundProxy.NoProxy())
		}
	}
	lookup, source, err := withConfigurationFile(filepath.Join(t.TempDir(), "absent.env"), shell)
	if err != nil {
		t.Fatal(err)
	}
	_, err = LoadWithProxyFrom(lookup, source)
	if err == nil || !strings.Contains(err.Error(), "in your shell") || !strings.Contains(err.Error(), "unset https_proxy") ||
		strings.Contains(err.Error(), "config.env") {
		t.Fatalf("error = %v, want both spellings named with the shell", err)
	}
}
