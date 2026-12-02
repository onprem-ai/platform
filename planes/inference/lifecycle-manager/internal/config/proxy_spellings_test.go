package config

import (
	"strings"
	"testing"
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
