// Package enginesetup says what the container engine's own setup lacks for
// the images it downloads itself: the outbound proxy the platform uses, and
// a machine trust store it has not read yet. Docker and Podman take both from
// the machine, never from the platform, so the control plane's install and
// the inference node's say here what the administrator sets, ready to paste.
// Nothing here changes the machine.
package enginesetup

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Message is one operator message: what is wrong, why, and the numbered steps
// (DEVELOPMENT.md, "Error messages: layout, length and cropping"). Each
// program prints it in its own layout type.
type Message struct {
	What  string
	Cause []string
	Fix   []string
}

// Engine is the machine's container engine as these checks see it.
type Engine struct {
	Podman bool
	// HTTPSProxy and HTTPProxy are the engine's own proxy settings, as it
	// reports them (GET /info); empty when it has none.
	HTTPSProxy string
	HTTPProxy  string
}

// Name is the engine's name as an operator reads it.
func (e Engine) Name() string {
	if e.Podman {
		return "Podman"
	}
	return "Docker"
}

// proxy is the setting an HTTPS download takes, and the plain one when it is
// the only one: an engine that has any proxy was set up by someone.
func (e Engine) proxy() string {
	if value := strings.TrimSpace(e.HTTPSProxy); value != "" {
		return value
	}
	return strings.TrimSpace(e.HTTPProxy)
}

// dockerDesktopProxy is the address Docker Desktop reports for the proxy it
// runs inside its own virtual machine, on every machine and also when that
// machine uses no proxy: it says nothing about the operator's.
const dockerDesktopProxy = "http.docker.internal"

// signInPlaceholder stands where the proxy's sign-in belongs in a line to
// paste. A shown line never holds the password.
const signInPlaceholder = "<user>:<password>"

// Proxy is what comparing the engine's proxy with the platform's found.
type Proxy int

const (
	// ProxyAgrees: the platform uses no proxy, or the engine has the same.
	ProxyAgrees Proxy = iota
	// ProxyMissing: the platform uses a proxy and the engine has none.
	ProxyMissing
	// ProxyDiffers: the engine uses another proxy. Both work when each
	// reaches the internet, so this is said and stops nothing.
	ProxyDiffers
)

// CompareProxy compares the engine's own proxy with platformProxy, the
// address the platform's own connections use ("" for none). The sign-ins are
// not compared: Docker reports its own as xxxxx.
func CompareProxy(engine Engine, platformProxy string) Proxy {
	own := engine.proxy()
	switch {
	case strings.TrimSpace(platformProxy) == "":
		return ProxyAgrees
	case own == "":
		return ProxyMissing
	case hostAndPort(own) == hostAndPort(platformProxy), strings.HasPrefix(hostAndPort(own), dockerDesktopProxy):
		return ProxyAgrees
	}
	return ProxyDiffers
}

// MissingProxy is the refusal of an install whose engine has no proxy while
// the platform uses platformProxy, before it downloads anything: exceptions
// is the platform's NO_PROXY, run the command the operator repeats
// ("install").
func MissingProxy(engine Engine, platformProxy, exceptions, run string) Message {
	name := engine.Name()
	return Message{
		What: fmt.Sprintf("%s has no outbound proxy, so it cannot download the images.", name),
		Cause: []string{
			fmt.Sprintf("this %s uses the proxy %s", run, shownAddress(platformProxy)),
			fmt.Sprintf("%s downloads the images itself, with a proxy setting of its own, which is empty", name),
		},
		Fix: append(proxySteps(engine, platformProxy, exceptions), fmt.Sprintf("Run the %s again.", run)),
	}
}

// DifferentProxy is the line that names both proxies when they differ.
func DifferentProxy(engine Engine, platformProxy, run string) string {
	return fmt.Sprintf("%s downloads the images through its own proxy, %s. This %s uses %s. Both must reach the internet.",
		engine.Name(), shownAddress(engine.proxy()), run, shownAddress(platformProxy))
}

// proxySteps give the engine the platform's proxy: one line that writes the
// setting, and the restart that applies it.
func proxySteps(engine Engine, platformProxy, exceptions string) []string {
	https, no := "HTTPS_PROXY="+addressToComplete(platformProxy), "NO_PROXY="+exceptions
	var file, reload string
	var lines []string
	if engine.Podman {
		file, reload = "/etc/containers/containers.conf.d/proxy.conf", "sudo systemctl restart podman.socket podman.service"
		environment := `"` + https + `"`
		if exceptions != "" {
			environment += `, "` + no + `"`
		}
		lines = []string{"[engine]", "env = [" + environment + "]"}
	} else {
		file = "/etc/systemd/system/docker.service.d/http-proxy.conf"
		reload = "sudo systemctl daemon-reload && sudo systemctl restart docker (this restarts every container on this machine)"
		// A unit file reads % as the start of a specifier; %% is the sign itself.
		lines = []string{"[Service]", `Environment="` + strings.ReplaceAll(https, "%", "%%") + `"`}
		if exceptions != "" {
			lines = append(lines, `Environment="`+strings.ReplaceAll(no, "%", "%%")+`"`)
		}
	}
	quoted := make([]string, len(lines))
	for index, line := range lines {
		quoted[index] = "'" + strings.ReplaceAll(line, "'", `'\''`) + "'"
	}
	steps := []string{fmt.Sprintf("sudo mkdir -p %s && printf '%%s\\n' %s | sudo tee %s",
		filepath.Dir(file), strings.Join(quoted, " "), file)}
	if strings.Contains(https, signInPlaceholder) {
		note := "In that file, put the proxy's sign-in in place of " + signInPlaceholder
		if !engine.Podman {
			note += ", with every % written as %%"
		}
		steps = append(steps, note)
	}
	return append(steps, reload)
}

// parsed is a proxy address as a URL; one without a scheme is an HTTP proxy,
// as every program that reads the variables takes it. nil when it is none.
func parsed(address string) *url.URL {
	address = strings.TrimSpace(address)
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" {
		return nil
	}
	return parsed
}

func hostAndPort(address string) string {
	parsed := parsed(address)
	if parsed == nil {
		return ""
	}
	port := parsed.Port()
	if port == "" {
		port = map[string]string{"https": "443"}[parsed.Scheme]
	}
	if port == "" {
		port = "80"
	}
	return strings.ToLower(parsed.Hostname()) + ":" + port
}

// shownAddress is a proxy address as a message names it, without its sign-in.
func shownAddress(address string) string {
	return withSignIn(address, "[REDACTED]")
}

// addressToComplete is a proxy address in a line to paste, its sign-in a
// placeholder.
func addressToComplete(address string) string {
	return withSignIn(address, signInPlaceholder)
}

func withSignIn(address, signIn string) string {
	parsed := parsed(address)
	if parsed == nil {
		return signIn
	}
	if parsed.User == nil {
		return parsed.Scheme + "://" + parsed.Host
	}
	return parsed.Scheme + "://" + signIn + "@" + parsed.Host
}

// dockerPIDFiles are written by Docker when it starts, so their time is the
// start's. Podman has none: it is started for each use and reads the trust
// store anew.
var dockerPIDFiles = []string{"/run/docker.pid", "/var/run/docker.pid"}

// trustStoreBundles are the files the distributions' own commands build the
// machine's trust store into (update-ca-certificates, update-ca-trust), the
// ones Docker reads.
var trustStoreBundles = []string{
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	"/var/lib/ca-certificates/ca-bundle.pem",
}

// UnreadTrustStore is a machine trust store that changed after Docker started.
type UnreadTrustStore struct {
	Changed, DockerStarted time.Time
}

// TrustStoreDockerHasNotRead answers the machine's trust store when it changed
// after Docker started, nil when it did not or when this machine does not say
// (no Docker, or files this program cannot see). root is the machine's file
// system, "/" outside a test.
func TrustStoreDockerHasNotRead(root string) *UnreadTrustStore {
	started, found := newestOf(root, dockerPIDFiles)
	if !found {
		return nil
	}
	changed, found := newestOf(root, trustStoreBundles)
	if !found || !changed.After(started) {
		return nil
	}
	return &UnreadTrustStore{Changed: changed, DockerStarted: started}
}

func newestOf(root string, paths []string) (time.Time, bool) {
	var newest time.Time
	for _, path := range paths {
		if information, err := os.Stat(filepath.Join(root, path)); err == nil && information.ModTime().After(newest) {
			newest = information.ModTime()
		}
	}
	return newest, !newest.IsZero()
}

// Cause says why Docker still refuses the certificate.
func (u UnreadTrustStore) Cause() string {
	const layout = "2006-01-02 15:04 MST"
	return fmt.Sprintf("Docker was not restarted after a certificate authority was added: this machine's trust store changed at %s, "+
		"Docker started at %s and reads it only then", u.Changed.Format(layout), u.DockerStarted.Format(layout))
}

// RestartDockerStep makes Docker read the trust store.
const RestartDockerStep = "sudo systemctl restart docker (this restarts every container on this machine)"
