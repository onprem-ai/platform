package enginesetup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTheEnginesProxyIsComparedWithoutItsSpellingOrSignIn(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		engine   Engine
		platform string
		want     Proxy
	}{
		{"no proxy anywhere", Engine{}, "", ProxyAgrees},
		{"only the engine has one", Engine{HTTPSProxy: "http://proxy.example.test:3128"}, "", ProxyAgrees},
		{"the engine has none", Engine{}, "http://proxy.example.test:3128", ProxyMissing},
		{"the same", Engine{HTTPSProxy: "http://proxy.example.test:3128"}, "http://proxy.example.test:3128", ProxyAgrees},
		{"the same in another spelling", Engine{HTTPSProxy: "PROXY.example.test:80/"}, "http://proxy.example.test", ProxyAgrees},
		{"the same with the sign-in Docker hides", Engine{HTTPSProxy: "http://xxxxx:xxxxx@proxy.example.test:3128"},
			"http://operator:___probe___@proxy.example.test:3128", ProxyAgrees},
		{"only the plain setting", Engine{HTTPProxy: "http://proxy.example.test:3128"}, "http://proxy.example.test:3128", ProxyAgrees},
		{"another one", Engine{HTTPSProxy: "http://other.example.test:3128"}, "http://proxy.example.test:3128", ProxyDiffers},
		{"another port", Engine{HTTPSProxy: "http://proxy.example.test:8080"}, "http://proxy.example.test:3128", ProxyDiffers},
		{"Docker Desktop's own", Engine{HTTPSProxy: "http.docker.internal:3128"}, "http://proxy.example.test:3128", ProxyAgrees},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if got := CompareProxy(scenario.engine, scenario.platform); got != scenario.want {
				t.Fatalf("CompareProxy = %d, want %d", got, scenario.want)
			}
		})
	}
}

// TestTheStepsWriteTheEnginesSetting runs the first step the way an operator
// pastes it (its paths moved into a temporary folder, without sudo) and reads
// the file it wrote.
func TestTheStepsWriteTheEnginesSetting(t *testing.T) {
	for _, scenario := range []struct {
		name       string
		engine     Engine
		proxy      string
		exceptions string
		file       string
		want       string
		restart    string
	}{
		{"Docker", Engine{}, "http://proxy.example.test:3128", "10.0.0.0/8,.example.test",
			"/etc/systemd/system/docker.service.d/http-proxy.conf",
			"[Service]\nEnvironment=\"HTTPS_PROXY=http://proxy.example.test:3128\"\nEnvironment=\"NO_PROXY=10.0.0.0/8,.example.test\"\n",
			"sudo systemctl daemon-reload && sudo systemctl restart docker (this restarts every container on this machine)"},
		{"Podman without exceptions", Engine{Podman: true}, "proxy.example.test:3128", "",
			"/etc/containers/containers.conf.d/proxy.conf",
			"[engine]\nenv = [\"HTTPS_PROXY=http://proxy.example.test:3128\"]\n",
			"sudo systemctl restart podman.socket podman.service"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			message := MissingProxy(scenario.engine, scenario.proxy, scenario.exceptions, "install")
			root := t.TempDir()
			step := strings.ReplaceAll(strings.ReplaceAll(message.Fix[0], "sudo ", ""), "/etc/", root+"/etc/")
			if output, err := exec.Command("sh", "-c", step).CombinedOutput(); err != nil { //nolint:gosec // the step under test
				t.Fatalf("%s: %v\n%s", step, err, output)
			}
			written, err := os.ReadFile(filepath.Join(root, scenario.file)) //nolint:gosec // the test's own folder
			if err != nil || string(written) != scenario.want {
				t.Fatalf("the step wrote %q (%v), want %q", written, err, scenario.want)
			}
			if len(message.Fix) != 3 || message.Fix[1] != scenario.restart || message.Fix[2] != "Run the install again." {
				t.Fatalf("Fix = %q", message.Fix)
			}
		})
	}
}

func TestTheProxysSignInIsNeverShown(t *testing.T) {
	const proxy = "http://operator:___probe___%40@proxy.example.test:3128"
	message := MissingProxy(Engine{}, proxy, "", "install")
	all := message.What + strings.Join(message.Cause, "\n") + strings.Join(message.Fix, "\n") +
		DifferentProxy(Engine{HTTPSProxy: proxy}, proxy, "install")
	if strings.Contains(all, "___probe___") || strings.Contains(all, "operator") {
		t.Fatalf("the sign-in is shown:\n%s", all)
	}
	if !strings.Contains(message.Fix[0], "http://<user>:<password>@proxy.example.test:3128") ||
		!strings.Contains(message.Fix[1], "every % written as %%") {
		t.Fatalf("Fix = %q", message.Fix)
	}
	if len(all) > 1000 {
		t.Fatalf("the message is %d characters", len(all))
	}
}

func TestATrustStoreThatChangedAfterDockerStartedIsNamed(t *testing.T) {
	root := t.TempDir()
	started := time.Date(2026, 12, 25, 7, 36, 0, 0, time.UTC)
	write := func(path string, at time.Time) {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	const bundle = "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem"
	write(bundle, started.Add(time.Hour))
	if unread := TrustStoreDockerHasNotRead(root); unread != nil {
		t.Fatalf("a machine that does not say when Docker started answered %+v", unread)
	}
	write("/run/docker.pid", started)
	unread := TrustStoreDockerHasNotRead(root)
	if unread == nil || !unread.Changed.Equal(started.Add(time.Hour)) || !unread.DockerStarted.Equal(started) {
		t.Fatalf("unread = %+v", unread)
	}
	if cause := unread.Cause(); !strings.HasPrefix(cause, "Docker was not restarted after a certificate authority was added") {
		t.Fatalf("Cause = %q", cause)
	}
	write("/run/docker.pid", started.Add(2*time.Hour))
	if unread := TrustStoreDockerHasNotRead(root); unread != nil {
		t.Fatalf("Docker started after the change, and still %+v", unread)
	}
}
