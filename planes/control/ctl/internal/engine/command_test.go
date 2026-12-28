package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// recorder answers every command from a table and records the command lines.
type recorder struct {
	calls   []string
	answers map[string]string
	fails   map[string]error
}

func (r *recorder) run(_ context.Context, _ io.Writer, environment []string, program string, arguments ...string) (string, error) {
	line := program + " " + strings.Join(arguments, " ")
	r.calls = append(r.calls, line)
	if !slices.ContainsFunc(environment, func(entry string) bool { return strings.HasPrefix(entry, "DOCKER_HOST=unix://") }) && program == "docker" {
		return "", errors.New("docker ran without DOCKER_HOST")
	}
	answer := ""
	for part, text := range r.answers {
		if strings.Contains(line, part) {
			answer = text
		}
	}
	for part, err := range r.fails {
		if strings.Contains(line, part) {
			return answer, err
		}
	}
	return answer, nil
}

func newCommand(name, socket string, r *recorder) Command {
	return Command{Name: name, Socket: socket, Directory: "/opt/onprem-ai/control-plane", Run: r.run}
}

func TestEveryOperationRunsTheDockerCommandLineAgainstTheEnginesSocket(t *testing.T) {
	for _, engine := range []string{Docker, Podman} {
		r := &recorder{}
		command := newCommand(engine, "/run/test.sock", r)
		ctx := context.Background()
		_ = command.Validate(ctx, Release{})
		_ = command.PullImages(ctx, Release{}, nil)
		_, _ = command.EngineProxy(ctx)
		_, _ = command.RunOnce(ctx, Release{}, "init", nil, nil)
		_ = command.StartAndWaitHealthy(ctx, Release{}, nil, time.Minute, nil)
		_ = command.StartService(ctx, Release{}, "backend", time.Minute)
		_ = command.StopStack(ctx)
		_, _ = command.ListServices(ctx)
		_, _ = command.Exec(ctx, "backend", []string{"true"})
		_ = command.Remove(ctx, false)
		for _, call := range r.calls {
			if !strings.HasPrefix(call, "docker ") {
				t.Errorf("%s: ran %q, not the docker command line", engine, call)
			}
			if strings.Contains(call, "podman") {
				t.Errorf("%s: ran %q, which names podman", engine, call)
			}
		}
	}
}

// TestEngineProxyReadsTheEnginesOwnProxySettingFromItsOwnAnswer: the adapter
// asks the engine itself, with the one command that answers its settings as
// JSON, and reads the three proxy fields from it; an answer without a field
// is that field unset, an answer that is not JSON names its first line, and
// an engine that does not answer names its own reason. Both engines are
// driven through the same socket and the same command.
func TestEngineProxyReadsTheEnginesOwnProxySettingFromItsOwnAnswer(t *testing.T) {
	for _, name := range []string{Docker, Podman} {
		t.Run(name, func(t *testing.T) {
			r := &recorder{answers: map[string]string{"{{json .}}": `{"HTTPProxy":"http://http-proxy.example.com:3128","HTTPSProxy":"http://user:password@https-proxy.example.com:3128","NoProxy":"localhost"}`}}
			setting, err := newCommand(name, "/run/test.sock", r).EngineProxy(context.Background())
			if err != nil || setting != (EngineProxySetting{
				HTTPProxy:  "http://http-proxy.example.com:3128",
				HTTPSProxy: "http://user:password@https-proxy.example.com:3128",
				NoProxy:    "localhost",
				Reported:   true,
			}) {
				t.Fatalf("%s: got %+v, %v", name, setting, err)
			}
			asked := false
			for _, call := range r.calls {
				if strings.Contains(call, "info --format {{json .}}") {
					asked = true
				}
			}
			if !asked {
				t.Fatalf("%s: the engine was not asked with its own info command: %v", name, r.calls)
			}
		})
	}
	r := &recorder{answers: map[string]string{"{{json .}}": `{"HTTPProxy":"http://proxy.example.com:3128"}`}}
	setting, err := newCommand(Docker, "", r).EngineProxy(context.Background())
	if err != nil || setting != (EngineProxySetting{HTTPProxy: "http://proxy.example.com:3128", Reported: true}) {
		t.Fatalf("fields the answer does not carry are unset, got %+v, %v", setting, err)
	}
	r = &recorder{answers: map[string]string{"{{json .}}": `{"HttpProxy":"","HttpsProxy":"","NoProxy":""}`}}
	if setting, err = newCommand(Docker, "", r).EngineProxy(context.Background()); err != nil || setting != (EngineProxySetting{Reported: true}) {
		t.Fatalf("an engine without a proxy says so, got %+v, %v", setting, err)
	}
	r = &recorder{answers: map[string]string{"{{json .}}": `{"ServerVersion":"1"}`}}
	if setting, err = newCommand(Podman, "", r).EngineProxy(context.Background()); err != nil || setting != (EngineProxySetting{}) {
		t.Fatalf("an answer without the fields reports no setting, got %+v, %v", setting, err)
	}
	r = &recorder{answers: map[string]string{"{{json .}}": `not the engine's answer`}}
	if _, err = newCommand(Docker, "", r).EngineProxy(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "not the engine's answer") || !strings.Contains(err.Error(), "could not read the engine's proxy setting") {
		t.Fatalf("an unreadable answer names itself, got %v", err)
	}
	r = &recorder{fails: map[string]error{" info ": errors.New("___probe___ the engine did not answer")}}
	if _, err = newCommand(Docker, "", r).EngineProxy(context.Background()); err == nil ||
		!strings.Contains(err.Error(), "___probe___ the engine did not answer") {
		t.Fatalf("an engine that does not answer names its own reason, got %v", err)
	}
}

// TestTheFakeAnswersItsOwnProxySettingAsTheAdapterWould: the fake answers the
// setting it was given, records the operation in the control plane's own
// words, and fails the way the tests need it to fail.
func TestTheFakeAnswersItsOwnProxySettingAsTheAdapterWould(t *testing.T) {
	fake := &Fake{ProxySetting: EngineProxySetting{HTTPSProxy: "http://proxy.example.com:3128"}}
	setting, err := fake.EngineProxy(t.Context())
	if err != nil || setting != fake.ProxySetting || !slices.Contains(fake.Calls, "engine-proxy") {
		t.Fatalf("got %+v, %v, calls %v", setting, err, fake.Calls)
	}
	fake.Fail = func(operation string) error {
		if operation == "engine-proxy" {
			return errors.New("___probe___ the engine did not answer")
		}
		return nil
	}
	if _, err = fake.EngineProxy(t.Context()); err == nil || !strings.Contains(err.Error(), "___probe___") {
		t.Fatalf("the failure was lost: %v", err)
	}
}

func TestStartingNeverPullsAndAStartOfOneServiceLeavesItsDependencies(t *testing.T) {
	r := &recorder{}
	command := newCommand(Docker, "", r)
	_ = command.StartAndWaitHealthy(context.Background(), Release{}, nil, 5*time.Minute, nil)
	_ = command.StartService(context.Background(), Release{}, "backend", time.Minute)
	if !strings.Contains(r.calls[0], "up --detach --pull never --wait --wait-timeout 300 --remove-orphans") {
		t.Errorf("the whole stack: %s", r.calls[0])
	}
	if !strings.Contains(r.calls[1], "--no-deps --pull never") || !strings.HasSuffix(r.calls[1], " backend") || strings.Contains(r.calls[1], "--remove-orphans") {
		t.Errorf("one service: %s", r.calls[1])
	}
}

func TestAFailedStartNamesTheServicesThatAreNotHealthy(t *testing.T) {
	r := &recorder{
		fails: map[string]error{" up ": errors.New("docker compose up exited with 1: dependency failed to start")},
		answers: map[string]string{" ps ": `{"Service":"postgres","State":"running","Health":"healthy","Status":"Up 1 minute (healthy)"}
{"Service":"backend","State":"running","Health":"unhealthy","Status":"Up 1 minute (unhealthy)"}
{"Service":"init","State":"exited","ExitCode":0,"Status":"Exited (0)"}`},
	}
	err := newCommand(Docker, "", r).StartAndWaitHealthy(context.Background(), Release{}, nil, time.Minute, nil)
	if err == nil || !strings.Contains(err.Error(), "dependency failed to start") || !strings.Contains(err.Error(), "backend (Up 1 minute (unhealthy))") ||
		strings.Contains(err.Error(), "postgres (") || strings.Contains(err.Error(), "init (") {
		t.Fatalf("got %v", err)
	}
}

func TestTheServiceListIsTypedWithItsLabels(t *testing.T) {
	services, err := parseServices(`{"Service":"backend","State":"running","Health":"healthy","ExitCode":0,"Status":"Up","Labels":"ai.onprem.keep-running=restart-when-unhealthy,com.docker.compose.depends_on=redis:service_healthy:false,init:service_completed_successfully:false,com.docker.compose.service=backend"}
{"Service":"init","State":"exited","ExitCode":1,"Status":"Exited (1)","Labels":""}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(services) != 2 || services[0].Labels["ai.onprem.keep-running"] != "restart-when-unhealthy" ||
		services[0].Labels["com.docker.compose.depends_on"] != "redis:service_healthy:false,init:service_completed_successfully:false" ||
		services[0].Labels["com.docker.compose.service"] != "backend" {
		t.Fatalf("services %+v", services)
	}
	if services[1].Finished() || services[1].Running() {
		t.Fatal("a one-shot that exited with 1 is neither finished nor running")
	}
	array, err := parseServices(`[{"Service":"init","State":"exited","ExitCode":0}]`)
	if err != nil || !array[0].Finished() {
		t.Fatalf("an array: %+v %v", array, err)
	}
	if _, err := parseServices("not json"); err == nil {
		t.Fatal("unreadable output was accepted")
	}
}

func TestOnlyPodmanReloadsItsNetworksAfterAFirewallReload(t *testing.T) {
	r := &recorder{}
	_ = newCommand(Docker, "", r).AfterFirewallReload(context.Background())
	if len(r.calls) != 0 {
		t.Fatalf("Docker ran %v", r.calls)
	}
	_ = newCommand(Podman, "", r).AfterFirewallReload(context.Background())
	if len(r.calls) != 1 || r.calls[0] != "systemd-run --quiet --wait --collect --pipe podman network reload --all" {
		t.Fatalf("Podman ran %v", r.calls)
	}
}

func TestPodmanOnTheHostKeepsItsNetworksAcrossFirewallReloads(t *testing.T) {
	r := &recorder{answers: map[string]string{"show": "LoadState=loaded\nActiveState=active\n"}}
	_ = newCommand(Docker, "", r).KeepNetworksAcrossFirewallReloads(context.Background())
	inJob := newCommand(Podman, "", r)
	inJob.InUpdateJob = true
	_ = inJob.KeepNetworksAcrossFirewallReloads(context.Background())
	if len(r.calls) != 0 {
		t.Fatalf("Docker or the update job ran %v", r.calls)
	}
	if err := newCommand(Podman, "", r).KeepNetworksAcrossFirewallReloads(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"systemctl show --property=LoadState,ActiveState firewalld.service",
		"systemctl enable netavark-firewalld-reload.service",
		"systemctl start netavark-firewalld-reload.service",
	}
	if !slices.Equal(r.calls, want) {
		t.Fatalf("Podman ran %v, want %v", r.calls, want)
	}
}

// TestAStoppedFirewalldGetsTheUnitEnabledOnly: started without firewalld,
// the unit would fail; enabled, it starts with firewalld.
func TestAStoppedFirewalldGetsTheUnitEnabledOnly(t *testing.T) {
	r := &recorder{answers: map[string]string{"show": "LoadState=loaded\nActiveState=inactive\n"}}
	if err := newCommand(Podman, "", r).KeepNetworksAcrossFirewallReloads(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(r.calls, "systemctl enable netavark-firewalld-reload.service") ||
		slices.Contains(r.calls, "systemctl start netavark-firewalld-reload.service") {
		t.Fatalf("want the unit enabled and not started: %v", r.calls)
	}
}

// TestAMachineWithoutFirewalldNeedsNoReloadUnit: some distributions ship
// netavark without the unit, and no firewalld reload can drop the networks.
func TestAMachineWithoutFirewalldNeedsNoReloadUnit(t *testing.T) {
	r := &recorder{answers: map[string]string{"show": "LoadState=not-found\nActiveState=inactive\n"}}
	if err := newCommand(Podman, "", r).KeepNetworksAcrossFirewallReloads(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 1 {
		t.Fatalf("want only the question, got %v", r.calls)
	}
}

// TestASystemdThatDoesNotAnswerIsAFailureNotAStoppedFirewalld: the failure
// carries systemd's own words.
func TestASystemdThatDoesNotAnswerIsAFailureNotAStoppedFirewalld(t *testing.T) {
	r := &recorder{
		answers: map[string]string{"show": "Failed to connect to bus: No such file or directory\n"},
		fails:   map[string]error{"show": errors.New("exit status 1")},
	}
	err := newCommand(Podman, "", r).KeepNetworksAcrossFirewallReloads(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Failed to connect to bus") {
		t.Fatalf("want systemd's own words, got %v", err)
	}
}

// TestOnlyPodmansOwnSocketIsEnabledAndOnlyOnTheHost: the check changes
// nothing; enabling the socket is a step of its own, for Podman's socket for
// root on the host only.
func TestOnlyPodmansOwnSocketIsEnabledAndOnlyOnTheHost(t *testing.T) {
	r := &recorder{}
	inJob := newCommand(Podman, DockerSocketPath, r)
	inJob.InUpdateJob = true
	for _, command := range []Command{newCommand(Docker, "", r), inJob, newCommand(Podman, "/run/user/1000/podman/podman.sock", r)} {
		if err := command.EnableEngine(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.calls) != 0 {
		t.Fatalf("Docker, the update job or a socket of the machine's own started %v", r.calls)
	}
	if err := newCommand(Podman, PodmanSocketPath, r).EnableEngine(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.calls, []string{"systemctl enable --now podman.socket"}) {
		t.Fatalf("Podman ran %v", r.calls)
	}
	failing := &recorder{answers: map[string]string{"podman.socket": "Unit podman.socket not found."}, fails: map[string]error{"podman.socket": errors.New("exit status 1")}}
	var refusal *CheckError
	if err := newCommand(Podman, "", failing).EnableEngine(context.Background()); !errors.As(err, &refusal) ||
		refusal.Code != "podman-socket-not-started" || !strings.Contains(refusal.Message, "Unit podman.socket not found.") {
		t.Fatalf("want the refusal with systemd's reason, got %v", err)
	}
}

func TestTheSocketIsTheEnginesUnlessOneIsGiven(t *testing.T) {
	if (Command{Name: Podman}).SocketPath() != PodmanSocketPath || (Command{}).SocketPath() != DockerSocketPath ||
		(Command{Name: Podman, Socket: DockerSocketPath}).SocketPath() != DockerSocketPath {
		t.Fatal("wrong sockets")
	}
}

// TestAgainstARealEngine runs the adapter against a running engine when one is
// named: ONPREMAI_ENGINE_TEST_SOCKET (for example a rootless Podman API
// socket, /run/user/1000/podman/podman.sock) and ONPREMAI_ENGINE_TEST_NAME
// (docker or podman; podman when empty). A two-service stack: a dependency
// that becomes healthy late, a service that waits for it, a restart that keeps
// the container, a stop, a removal by hand and a start of that one service.
func TestAgainstARealEngine(t *testing.T) {
	socket := os.Getenv("ONPREMAI_ENGINE_TEST_SOCKET")
	if socket == "" {
		t.Skip("ONPREMAI_ENGINE_TEST_SOCKET names no engine socket")
	}
	name := os.Getenv("ONPREMAI_ENGINE_TEST_NAME")
	if name == "" {
		name = Podman
	}
	if name != Docker && name != Podman {
		t.Fatalf("ONPREMAI_ENGINE_TEST_NAME is %q; it is docker or podman", name)
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("no docker command line")
	}
	directory := t.TempDir()
	if err := os.WriteFile(filepath.Join(directory, "compose.yaml"), []byte(`services:
  db:
    image: docker.io/library/alpine:3
    command: ["sh", "-c", "sleep 3; touch /tmp/ready; sleep infinity"]
    healthcheck: {test: ["CMD", "test", "-f", "/tmp/ready"], interval: 1s, retries: 30}
    labels: {ai.onprem.keep-running: report-only}
  app:
    image: docker.io/library/alpine:3
    command: ["sleep", "infinity"]
    depends_on: {db: {condition: service_healthy}}
    labels: {ai.onprem.keep-running: restart-when-unhealthy}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	command := Command{Name: name, Socket: socket, Directory: directory}
	ctx := t.Context()
	t.Cleanup(func() { _ = command.Remove(context.Background(), true) })
	if err := command.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if err := command.StartAndWaitHealthy(ctx, Release{}, nil, time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	services, err := command.ListServices(ctx)
	if err != nil || len(services) != 2 {
		t.Fatalf("%+v %v", services, err)
	}
	for _, service := range services {
		if !service.Running() || (service.Service == "db" && service.Health != "healthy") ||
			(service.Service == "app" && service.Labels["ai.onprem.keep-running"] != "restart-when-unhealthy") {
			t.Fatalf("after the start: %+v", service)
		}
	}
	// The project's containers are named <project>-<service>-1, the
	// project being ProjectName on every machine.
	appContainer := ProjectName + "-app-1"
	containerID := func() string {
		t.Helper()
		id, err := command.docker(ctx, nil, "inspect", "--format", "{{.Id}}", appContainer)
		if err != nil {
			t.Fatalf("inspect %s: %v", appContainer, err)
		}
		return strings.TrimSpace(id)
	}
	before := containerID()
	if err := command.RestartService(ctx, "app", time.Minute); err != nil {
		t.Fatal(err)
	}
	if after := containerID(); after != before {
		t.Fatalf("RestartService replaced the container: %s, then %s", before, after)
	}
	if err := command.StopStack(ctx); err != nil {
		t.Fatal(err)
	}
	services, _ = command.ListServices(ctx)
	for _, service := range services {
		if service.Running() {
			t.Fatalf("after the stop: %+v", service)
		}
	}
	if err := command.StartAndWaitHealthy(ctx, Release{}, nil, time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	// A container removed by hand is created again, alone.
	if _, err := command.docker(ctx, nil, "rm", "--force", appContainer); err != nil {
		t.Fatal(err)
	}
	services, _ = command.ListServices(ctx)
	if slices.ContainsFunc(services, func(s ServiceState) bool { return s.Service == "app" }) {
		t.Fatalf("the removed container is still listed: %+v", services)
	}
	if err := command.StartService(ctx, Release{}, "app", time.Minute); err != nil {
		t.Fatal(err)
	}
	if output, err := command.Exec(ctx, "app", []string{"echo", "answered"}); err != nil || !strings.Contains(output, "answered") {
		t.Fatalf("exec: %q %v", output, err)
	}
}

func TestAFailedDockerCommandIsReducedToWhyItStopped(t *testing.T) {
	output := " Container onprem-ai-control-plane-backend-1  Recreate\n Container onprem-ai-control-plane-backend-1  Recreated\n" +
		" Container onprem-ai-control-plane-backend-1  Waiting\ncontainer onprem-ai-control-plane-backend-1 is unhealthy\n"
	if got := Reason(output); got != "container onprem-ai-control-plane-backend-1 is unhealthy" {
		t.Fatalf("reason = %q", got)
	}
	if got := Reason(" Container x  Started\n"); got != "Container x  Started" {
		t.Fatalf("all progress keeps the last line, got %q", got)
	}
}

// TestRestartServiceWaitsForHealthOnItsOwnClock: the wait after a restart asks
// the engine every 2 seconds until the service is healthy, and ends at its own
// deadline also when the container is gone from the list (before, a missing
// service waited forever). Virtual time: no real second passes.
func TestRestartServiceWaitsForHealthOnItsOwnClock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		polls := 0
		run := func(_ context.Context, _ io.Writer, _ []string, _ string, arguments ...string) (string, error) {
			if !slices.Contains(arguments, "ps") {
				return "", nil
			}
			polls++
			if polls < 4 {
				return `{"Service":"app","State":"running","Health":"starting","Status":"Up 1 second (health: starting)"}`, nil
			}
			return `{"Service":"app","State":"running","Health":"healthy","Status":"Up 6 seconds (healthy)"}`, nil
		}
		started := time.Now()
		if err := (Command{Run: run}).RestartService(t.Context(), "app", time.Minute); err != nil {
			t.Fatal(err)
		}
		if polls != 4 || time.Since(started) != 3*healthPoll {
			t.Fatalf("%d polls in %s, want 4 in %s", polls, time.Since(started), 3*healthPoll)
		}

		gone := func(_ context.Context, _ io.Writer, _ []string, _ string, arguments ...string) (string, error) {
			return "", nil
		}
		started = time.Now()
		err := (Command{Run: gone}).RestartService(t.Context(), "app", 10*time.Second)
		if err == nil || !strings.Contains(err.Error(), "did not become healthy within 10s: not listed") {
			t.Fatalf("a service gone from the list must end at the deadline with the reason, got %v", err)
		}
		if waited := time.Since(started); waited < 10*time.Second || waited > 10*time.Second+healthPoll {
			t.Fatalf("waited %s, want the 10s deadline", waited)
		}

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := (Command{Run: gone}).RestartService(ctx, "app", time.Minute); !errors.Is(err, context.Canceled) {
			t.Fatalf("a cancelled caller gets its own reason, got %v", err)
		}
	})
}

func TestTheConfigDirectoryIsTheDockerCommandLinesWhenOneIsGiven(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", "/root/.docker")
	var environment []string
	run := func(_ context.Context, _ io.Writer, given []string, _ string, _ ...string) (string, error) {
		environment = given
		return "", nil
	}
	_, _ = (Command{Run: run, ConfigDirectory: "/opt/onprem-ai/control-plane/state/docker-cli"}).ListServices(t.Context())
	if !slices.Contains(environment, "DOCKER_CONFIG=/opt/onprem-ai/control-plane/state/docker-cli") || slices.Contains(environment, "DOCKER_CONFIG=/root/.docker") {
		t.Fatalf("environment %v", environment)
	}
	_, _ = (Command{Run: run}).ListServices(t.Context())
	if !slices.Contains(environment, "DOCKER_CONFIG=/root/.docker") {
		t.Fatalf("without a config directory the caller's stays: %v", environment)
	}
}

func TestTheFakeAndTheAdapterNameTheSameLogCommand(t *testing.T) {
	fake := (&Fake{Name: Podman}).ServiceLogHint("backend")
	adapter := Command{Name: Podman}.ServiceLogHint("backend")
	if fake != adapter || !strings.HasPrefix(adapter, "sudo ") || !strings.Contains(adapter, "logs backend") {
		t.Fatalf("fake %q, adapter %q", fake, adapter)
	}
}

func TestAStartThatSucceededLeavesTheFakesServicesHealthy(t *testing.T) {
	fake := &Fake{Services: []ServiceState{
		{Service: "init", State: "exited"},
		{Service: "backend", State: "exited", ExitCode: 1},
		{Service: "edge", State: "running", Health: "unhealthy"},
	}}
	if err := fake.StartService(t.Context(), Release{}, "backend", time.Minute); err != nil {
		t.Fatal(err)
	}
	services, _ := fake.ListServices(t.Context())
	if !services[1].Running() || services[1].Health != "healthy" || services[2].Health != "unhealthy" {
		t.Fatalf("after a service's start: %+v", services)
	}
	fake.Fail = func(operation string) error { return errors.New("___probe___") }
	if err := fake.RestartService(t.Context(), "edge", time.Minute); err == nil {
		t.Fatal("the failure was lost")
	}
	if services, _ := (&Fake{Services: fake.Services}).ListServices(t.Context()); services[2].Health != "unhealthy" {
		t.Fatal("a failed restart changed the service")
	}
	fake.Fail = nil
	if err := fake.StartAndWaitHealthy(t.Context(), Release{}, nil, time.Minute, nil); err != nil {
		t.Fatal(err)
	}
	services, _ = fake.ListServices(t.Context())
	if !services[0].Finished() || services[2].Health != "healthy" {
		t.Fatalf("after the whole stack's start: %+v", services)
	}
}

// TestReleaseImagesAreComposesOwnListWithoutItsWarnings: the release's images
// are compose's own reading of the stack definition, one per line; a warning
// compose writes beside them (a sentence) is never taken for an image.
func TestReleaseImagesAreComposesOwnListWithoutItsWarnings(t *testing.T) {
	r := &recorder{answers: map[string]string{"config --images": `time="2026-11-20" level=warning msg="the attribute is obsolete"` + "\n" +
		"platform.registry.onprem.ai/platform/control-plane/backend@sha256:aa\npostgres:17\n\n"}}
	images, err := newCommand(Docker, "", r).ReleaseImages(context.Background(), Release{Files: []string{"/opt/onprem-ai/control-plane/compose.next.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(images, []string{"platform.registry.onprem.ai/platform/control-plane/backend@sha256:aa", "postgres:17"}) {
		t.Errorf("the images are %q", images)
	}
	if len(r.calls) != 1 || !strings.HasSuffix(r.calls[0], "--file /opt/onprem-ai/control-plane/compose.next.yaml config --images") {
		t.Errorf("the command lines are %q", r.calls)
	}
}

// TestAFailedStartCarriesWhatEveryServiceSaid: the caller of a failed start
// goes on to stop or replace containers, which takes their logs with them, so
// the failure itself carries the list of the services, the engine's record of
// each one that is not healthy, and every service's log, the unhealthy first.
func TestAFailedStartCarriesWhatEveryServiceSaid(t *testing.T) {
	// The first line that matches answers: the more exact lines come first.
	answers := []struct {
		part, answer string
		err          error
	}{
		{" up ", "", errors.New("docker compose up exited with 1: dependency failed to start")},
		{" ps --all --format json", `{"Service":"postgres","State":"running","Health":"healthy","Status":"Up 1 minute (healthy)"}
{"Service":"redis","State":"running","Health":"healthy","Status":"Up 1 minute (healthy)"}
{"Service":"api-gateway","State":"running","Health":"unhealthy","Status":"Up 1 minute (unhealthy)"}`, nil},
		{" ps --all --quiet api-gateway", "0123abcd", nil},
		{" ps --all", "NAME STATUS ___probe___ table", nil},
		{"inspect --format {{json .State}} 0123abcd", `{"Health":{"Status":"unhealthy","Log":[{"Output":"___probe___ connection refused"}]}}`, nil},
		{"--tail 2000 api-gateway", "2026-11-22T00:32:04Z ___probe___ the gateway's last line", nil},
		{"--tail 2000 postgres", "2026-11-22T00:31:00Z ___probe___ ready to accept connections", nil},
		{"--tail 2000 redis", "", errors.New("___probe___ the engine does not answer")},
	}
	run := func(_ context.Context, _ io.Writer, _ []string, program string, arguments ...string) (string, error) {
		line := program + " " + strings.Join(arguments, " ")
		for _, candidate := range answers {
			if strings.Contains(line, candidate.part) {
				return candidate.answer, candidate.err
			}
		}
		return "", nil
	}
	err := (Command{Run: run}).StartAndWaitHealthy(context.Background(), Release{}, nil, time.Minute, nil)
	var notHealthy *NotHealthyError
	if !errors.As(err, &notHealthy) {
		t.Fatalf("want a NotHealthyError, got %v", err)
	}
	var names []string
	texts := map[string]string{}
	for _, file := range notHealthy.Diagnostics {
		names = append(names, file.Name)
		texts[file.Name] = file.Text
		if file.Description == "" {
			t.Errorf("%s has no description", file.Name)
		}
	}
	if want := []string{"services.txt", "service-api-gateway.log", "service-postgres.log", "service-redis.log"}; !slices.Equal(names, want) {
		t.Fatalf("the files, the unhealthy service first: got %v, want %v", names, want)
	}
	if list := texts["services.txt"]; !strings.Contains(list, "___probe___ table") || !strings.Contains(list, "___probe___ connection refused") {
		t.Errorf("services.txt holds the list and the unhealthy service's health check answers: %s", list)
	}
	if !strings.Contains(texts["service-api-gateway.log"], "___probe___ the gateway's last line") {
		t.Errorf("the gateway's log: %s", texts["service-api-gateway.log"])
	}
	if !strings.Contains(texts["service-redis.log"], "not read") || !strings.Contains(texts["service-redis.log"], "___probe___ the engine does not answer") {
		t.Errorf("a log the engine does not give says why, and is not left out: %s", texts["service-redis.log"])
	}
}

// TestAStartThatFailsWithoutAnUnhealthyServiceReadsNoLogs: a missing image is
// not a question for the services' logs.
func TestAStartThatFailsWithoutAnUnhealthyServiceReadsNoLogs(t *testing.T) {
	r := &recorder{
		fails:   map[string]error{" up ": errors.New("docker compose up exited with 1: No such image")},
		answers: map[string]string{" ps ": `{"Service":"postgres","State":"running","Health":"healthy","Status":"Up (healthy)"}`},
	}
	err := newCommand(Docker, "", r).StartAndWaitHealthy(context.Background(), Release{}, nil, time.Minute, nil)
	var notHealthy *NotHealthyError
	if err == nil || errors.As(err, &notHealthy) {
		t.Fatalf("want the engine's own error, got %v", err)
	}
	for _, call := range r.calls {
		if strings.Contains(call, " logs ") {
			t.Errorf("read a log: %s", call)
		}
	}
}

// diagnosticsEngine answers a start that is not healthy, like an engine that
// refuses work on a finished context. onLog runs at each log read.
func diagnosticsEngine(onLog func(ctx context.Context, service string) (string, error)) func(context.Context, io.Writer, []string, string, ...string) (string, error) {
	return func(ctx context.Context, _ io.Writer, _ []string, program string, arguments ...string) (string, error) {
		line := program + " " + strings.Join(arguments, " ")
		if strings.Contains(line, " up ") {
			return "", errors.New("docker compose up exited with 1: dependency failed to start")
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		switch {
		case strings.Contains(line, " ps --all --format json"):
			return `{"Service":"api-gateway","State":"running","Health":"unhealthy","Status":"Up 1 minute (unhealthy)"}
{"Service":"redis","State":"running","Health":"healthy","Status":"Up 1 minute (healthy)"}`, nil
		case strings.Contains(line, "--tail 2000 "):
			return onLog(ctx, arguments[len(arguments)-1])
		}
		return "", nil
	}
}

// TestAStartPastItsDeadlineStillReadsWhatTheServicesSaid: the start's own
// deadline is used up when it fails, which is when the logs matter most.
func TestAStartPastItsDeadlineStillReadsWhatTheServicesSaid(t *testing.T) {
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	run := diagnosticsEngine(func(context.Context, string) (string, error) { return "___probe___ a log line", nil })
	err := (Command{Run: run}).StartAndWaitHealthy(ctx, Release{}, nil, time.Minute, nil)
	var notHealthy *NotHealthyError
	if !errors.As(err, &notHealthy) || len(notHealthy.Diagnostics) != 3 ||
		!strings.Contains(notHealthy.Diagnostics[1].Text, "___probe___ a log line") {
		t.Fatalf("the logs are read on a deadline of their own: %v", err)
	}
}

// TestAnInterruptedStartReadsNothing: the person stopped the command, so it
// ends at once with the start's own error.
func TestAnInterruptedStartReadsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	read := false
	run := diagnosticsEngine(func(context.Context, string) (string, error) { read = true; return "", nil })
	err := (Command{Run: run}).StartAndWaitHealthy(ctx, Release{}, nil, time.Minute, nil)
	var notHealthy *NotHealthyError
	if errors.As(err, &notHealthy) || read || err == nil {
		t.Fatalf("an interrupted start reads no logs: %v, read %v", err, read)
	}
}

// TestAnInterruptionStopsTheReading: Ctrl-C while the logs are read ends the
// reading; each log not read says why.
func TestAnInterruptionStopsTheReading(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := diagnosticsEngine(func(readCtx context.Context, service string) (string, error) {
		if service == "api-gateway" {
			cancel()
			<-readCtx.Done() // the interruption reaches the reading
			return "___probe___ the gateway's lines so far", readCtx.Err()
		}
		return "___probe___ must not be read", nil
	})
	err := (Command{Run: run}).StartAndWaitHealthy(ctx, Release{}, nil, time.Minute, nil)
	var notHealthy *NotHealthyError
	if !errors.As(err, &notHealthy) || len(notHealthy.Diagnostics) != 3 {
		t.Fatalf("the start still says which service is not healthy: %v", err)
	}
	gateway, redis := notHealthy.Diagnostics[1].Text, notHealthy.Diagnostics[2].Text
	if !strings.Contains(gateway, "___probe___ the gateway's lines so far") || !strings.Contains(gateway, "the reading stopped before its end: context canceled") {
		t.Errorf("a log read in part keeps its lines and says why it ends: %q", gateway)
	}
	if strings.Contains(redis, "must not be read") || !strings.Contains(redis, "not read: context canceled") {
		t.Errorf("a log after the interruption is not read and says why: %q", redis)
	}
}

func TestTheInstalledReleaseRunsWithTheInstallDirectorysComposeFiles(t *testing.T) {
	install := t.TempDir()
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(install, "compose.override.yaml"), []byte("services: {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &recorder{}
	command := Command{Name: Docker, Directory: data, InstallDirectory: install, Run: r.run}

	_ = command.StartAndWaitHealthy(context.Background(), Release{}, nil, time.Minute, nil)
	_, _ = command.Exec(context.Background(), "backend", []string{"true"})

	for _, call := range r.calls {
		if !strings.Contains(call, "compose") {
			continue
		}
		for _, want := range []string{
			"--project-directory " + data,
			"--file " + filepath.Join(install, "compose.yaml"),
			"--file " + filepath.Join(install, "compose.override.yaml"),
		} {
			if !strings.Contains(call, want) {
				t.Fatalf("%q lacks %q: compose finds no compose file in the data folder", call, want)
			}
		}
	}
}

func TestComposeGetsNoVariableTheStackCouldReadFromThisProcess(t *testing.T) {
	t.Setenv("CONTROL_PLANE_DATA_DIRECTORY", "/___probe___/elsewhere")
	t.Setenv("HTTPS_PROXY", "http://___probe___:3128")
	t.Setenv("DOCKER_HOST", "tcp://___probe___:2375")
	environment := Command{Name: Docker, ConfigDirectory: "/___probe___/docker-config"}.environment()
	for _, entry := range environment {
		for _, refused := range []string{"CONTROL_PLANE_DATA_DIRECTORY=", "HTTPS_PROXY=", "DOCKER_HOST=tcp://"} {
			if strings.HasPrefix(entry, refused) {
				t.Fatalf("compose gets %q: it would read it before the env file", entry)
			}
		}
	}
	if !slices.Contains(environment, "DOCKER_HOST=unix://"+DockerSocketPath) || !slices.Contains(environment, "DOCKER_CONFIG=/___probe___/docker-config") {
		t.Fatalf("compose lacks its socket or its config directory: %v", environment)
	}
	if !slices.ContainsFunc(environment, func(entry string) bool { return strings.HasPrefix(entry, "PATH=") }) {
		t.Fatalf("compose lacks PATH: %v", environment)
	}
}

func TestComposeGetsTheTwoFoldersFromTheLayoutNeverFromThisProcess(t *testing.T) {
	t.Setenv("CONTROL_PLANE_DATA_DIRECTORY", "/___probe___/elsewhere")
	t.Setenv("CONTROL_PLANE_INSTALL_DIRECTORY", "/___probe___/elsewhere")
	environment := Command{Name: Docker, InstallDirectory: "/opt/onprem-ai/control-plane", DataFolder: "/var/lib/onprem-ai/control-plane"}.environment()
	for _, want := range []string{"CONTROL_PLANE_INSTALL_DIRECTORY=/opt/onprem-ai/control-plane", "CONTROL_PLANE_DATA_DIRECTORY=/var/lib/onprem-ai/control-plane"} {
		if !slices.Contains(environment, want) {
			t.Errorf("compose lacks %q: %v", want, environment)
		}
	}
	for _, entry := range environment {
		if strings.Contains(entry, "___probe___") {
			t.Fatalf("compose gets this process's %q", entry)
		}
	}
}

func TestARecreatingStackForcesEveryStartToRecreate(t *testing.T) {
	r := &recorder{}
	command := newCommand(Docker, "", r).Recreating()
	_ = command.StartAndWaitHealthy(context.Background(), Release{}, []string{"postgres"}, time.Minute, nil)
	_ = command.StartService(context.Background(), Release{}, "backend", time.Minute)
	for _, call := range r.calls {
		if !strings.Contains(call, " up ") || !strings.Contains(call, "--force-recreate") {
			t.Errorf("a start of a recreating stack: %s", call)
		}
	}
	if !strings.HasSuffix(r.calls[0], " postgres") || !strings.HasSuffix(r.calls[1], " backend") {
		t.Errorf("the services come last: %v", r.calls)
	}
}

// TestAnImageDownloadThatStopsMovingFails: compose reports every layer while it
// downloads, so silence is a download that stopped.
func TestAnImageDownloadThatStopsMovingFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		command := Command{Name: Docker, Run: func(ctx context.Context, output io.Writer, _ []string, _ string, _ ...string) (string, error) {
			for range 3 { // slow, but moving: longer in all than the limit
				time.Sleep(pullStallLimit - time.Minute)
				_, _ = io.WriteString(output, " ___probe___ Downloading 1.049MB\n")
			}
			<-ctx.Done()
			return "", ctx.Err()
		}}
		start := time.Now()
		var log strings.Builder
		err := command.PullImages(t.Context(), Release{}, &log)
		if err == nil || !strings.Contains(err.Error(), "did not move for 10m0s") {
			t.Fatalf("PullImages() = %v, want the stalled download named", err)
		}
		if took := time.Since(start); took != 3*(pullStallLimit-time.Minute)+pullStallLimit {
			t.Fatalf("it ended after %s", took)
		}
		if log.String() != "" {
			t.Fatalf("the log holds the layers' progress: %q", log.String())
		}
	})
}

func TestAnImageDownloadsFailureNamesTheReasonWithoutTheProgress(t *testing.T) {
	got := Reason(" a58ecd4f0c86 Downloading 1.049MB\n a58ecd4f0c86 Extracting 1B\n a58ecd4f0c86 Pull complete 0B\nError response from daemon: ___probe___ denied\n")
	if got != "Error response from daemon: ___probe___ denied" {
		t.Fatalf("Reason() = %q", got)
	}
}

func TestTheEngineSaysWhetherItConfinesContainers(t *testing.T) {
	for answer, want := range map[string]bool{"null\n[\"name=seccomp,profile=builtin\",\"name=selinux\"]\n": true, "null\n[\"name=seccomp,profile=builtin\"]\n": false} {
		r := &recorder{answers: map[string]string{"SecurityOptions": answer}}
		got, err := newCommand(Podman, PodmanSocketPath, r).ConfinesContainers(context.Background())
		if err != nil || got != want {
			t.Errorf("%s: got %v (%v), want %v", answer, got, err, want)
		}
	}
}

// TestAnEngineThatAnsweredItsInfoWithAnErrorIsNotReadAsUnconfined: the
// docker command line exits with 0 and lists the error.
func TestAnEngineThatAnsweredItsInfoWithAnErrorIsNotReadAsUnconfined(t *testing.T) {
	r := &recorder{answers: map[string]string{"SecurityOptions": "[\"Error response from daemon: internal server error\"]\nnull\n"}}
	_, err := newCommand(Podman, PodmanSocketPath, r).ConfinesContainers(context.Background())
	if err == nil || !strings.Contains(err.Error(), "internal server error") {
		t.Fatalf("want the engine's error, got %v", err)
	}
}
