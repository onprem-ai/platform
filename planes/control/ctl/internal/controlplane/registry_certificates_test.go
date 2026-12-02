package controlplane

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/trustedauthorities"
)

// releaseImageReferences are the images a test release names: the
// platform's registry, Docker Hub (written as compose writes it, no
// registry), and a third registry.
var releaseImageReferences = []string{
	"platform.registry.onprem.ai/platform/control-plane/backend@sha256:" + strings.Repeat("a", 64),
	"postgres:17.11-alpine@sha256:" + strings.Repeat("b", 64),
	"quay.io/example/tool:v1",
}

// certsdMachine is an installer whose machine has the engine's configuration
// folder (/etc/docker or /etc/containers) and whose trusted folder holds one
// certificate authority, with the release naming releaseImageReferences.
func certsdMachine(t *testing.T, podman bool) (Installer, *testMachine, *engine.Fake, *fakeDistribution, []byte) {
	t.Helper()
	installer, machine, docker, distribution := newTestInstaller(t)
	if podman {
		installer.Engine = ContainerEngine{Name: EnginePodman, SocketPath: PodmanSocketPath}
		docker.Name = engine.Podman
	}
	docker.ReleaseImageReferences = releaseImageReferences
	if err := os.MkdirAll(filepath.Join(machine.Root, filepath.Dir(RegistryCertificatesRoot(installer.Engine))), 0o755); err != nil {
		t.Fatal(err)
	}
	authority := testCertificate(t, "___probe___ operator authority")
	writeTrustedFile(t, machine, "operator-ca.pem", authority)
	return installer, machine, docker, distribution, authority
}

func writeTrustedFile(t *testing.T, machine *testMachine, name string, content []byte) {
	t.Helper()
	folder := filepath.Join(machine.Root, Layout{}.TrustedCertificateAuthoritiesDirectory())
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, name), content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func registryFile(machine *testMachine, root, registry string) string {
	return filepath.Join(machine.Root, root, registry, trustedauthorities.RegistryFileName)
}

// TestTheInstallCreatesTheTrustedFolderAndNamesItInTheEnvironment: the
// machine's folder exists after the first install, root's and 0755, and .env
// names it for the compose file.
func TestTheInstallCreatesTheTrustedFolderAndNamesItInTheEnvironment(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	sha := distribution.publish(t, "4.5.0")

	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}

	folder := installer.Layout.TrustedCertificateAuthoritiesDirectory()
	if mode := machine.mode(t, folder); mode != 0o755 {
		t.Errorf("the folder is mode %o, want 755", mode)
	}
	if owner, ok := machine.owners[folder]; !ok || owner != 0 {
		t.Errorf("the folder was given to %d (%v), want root", owner, ok)
	}
	if !strings.Contains(machine.read(t, installer.Layout.EnvironmentFile()), "\nTRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY="+folder+"\n") {
		t.Errorf(".env does not name the folder:\n%s", machine.read(t, installer.Layout.EnvironmentFile()))
	}
}

// TestTheInstallLeavesAnExistingTrustedFolderAsItIs: a folder the operator
// made before the first install keeps its owner and mode.
func TestTheInstallLeavesAnExistingTrustedFolderAsItIs(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	folder := filepath.Join(machine.Root, installer.Layout.TrustedCertificateAuthoritiesDirectory())
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	sha := distribution.publish(t, "4.5.0")

	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}

	if mode := machine.mode(t, installer.Layout.TrustedCertificateAuthoritiesDirectory()); mode != 0o700 {
		t.Errorf("the operator's folder is mode %o, want it left at 700", mode)
	}
	if _, given := machine.owners[installer.Layout.TrustedCertificateAuthoritiesDirectory()]; given {
		t.Error("the operator's folder was given another owner")
	}
}

// TestTheInstallWritesEachRegistrysCertificateFileBeforeThePull pins the
// certs.d files on both engines: one file per registry the release pulls
// from, holding the folder's certificate, written before the pull. Docker
// never reads certs.d for Docker Hub, so it gets none on Docker; Podman
// reads it, so it gets one there.
func TestTheInstallWritesEachRegistrysCertificateFileBeforeThePull(t *testing.T) {
	for _, scenario := range []struct {
		name      string
		podman    bool
		root      string
		dockerHub bool
	}{
		{"Docker", false, trustedauthorities.DockerCertificatesDirectory, false},
		{"Podman", true, trustedauthorities.PodmanCertificatesDirectory, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			installer, machine, docker, distribution, authority := certsdMachine(t, scenario.podman)
			var said []string
			installer.Say = func(format string, arguments ...any) {
				said = append(said, strings.TrimSpace(fmt.Sprintf(format, arguments...)))
			}
			writtenAtPull := false
			docker.Fail = func(operation string) error {
				if strings.HasPrefix(operation, "pull") {
					_, err := os.Stat(registryFile(machine, scenario.root, "platform.registry.onprem.ai"))
					writtenAtPull = err == nil
				}
				return nil
			}
			sha := distribution.publish(t, "4.5.0")

			if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
				t.Fatal(err)
			}

			if !writtenAtPull {
				t.Error("the certificate file was not there when the images were pulled")
			}
			for _, registry := range []string{"platform.registry.onprem.ai", "quay.io"} {
				content, err := os.ReadFile(registryFile(machine, scenario.root, registry))
				if err != nil || strings.TrimSpace(string(content)) != strings.TrimSpace(string(authority)) {
					t.Errorf("%s's file holds %q (%v), want the folder's certificate", registry, content, err)
				}
				if !slices.Contains(said, "wrote "+filepath.Join(scenario.root, registry, trustedauthorities.RegistryFileName)) {
					t.Errorf("the install does not say it wrote %s's file: %q", registry, said)
				}
			}
			_, err := os.Stat(registryFile(machine, scenario.root, "docker.io"))
			if written := err == nil; written != scenario.dockerHub {
				t.Errorf("docker.io's file written: %v, want %v", written, scenario.dockerHub)
			}
		})
	}
}

// TestStartRewritesAndRemovesTheCertificateFilesAsTheFolderChanges: a start
// writes every registry's file again from the folder as it is now, also a
// registry the release no longer names (the inference node's container
// admission control writes its own registries' files on the same machine),
// and removes them when the folder holds no usable certificate. A file the
// platform did not write is never touched, and its folder stays.
func TestStartRewritesAndRemovesTheCertificateFilesAsTheFolderChanges(t *testing.T) {
	installer, machine, docker, distribution, _ := certsdMachine(t, false)
	sha := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	root := trustedauthorities.DockerCertificatesDirectory
	// The inference node's registry, written by its container admission
	// control, and the operator's own file beside the platform's.
	if _, err := trustedauthorities.WriteRegistryFile(filepath.Join(machine.Root, root), "models.example.com", []byte("old\n")); err != nil {
		t.Fatal(err)
	}
	operatorFile := filepath.Join(machine.Root, root, "quay.io", "ca.crt")
	if err := os.WriteFile(operatorFile, []byte("the operator's own\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	replaced := testCertificate(t, "___probe___ replaced authority")
	writeTrustedFile(t, machine, "operator-ca.pem", replaced)
	operator := Operator{Layout: installer.Layout, Machine: machine.Machine, Stack: docker, Engine: installer.Engine}

	if err := operator.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, registry := range []string{"platform.registry.onprem.ai", "quay.io", "models.example.com"} {
		if content, err := os.ReadFile(registryFile(machine, root, registry)); err != nil || string(content) != strings.TrimSpace(string(replaced))+"\n" {
			t.Errorf("%s's file holds %q (%v) after the start, want the folder's new certificate", registry, content, err)
		}
	}

	if err := os.Remove(filepath.Join(machine.Root, installer.Layout.TrustedCertificateAuthoritiesDirectory(), "operator-ca.pem")); err != nil {
		t.Fatal(err)
	}
	if err := operator.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, registry := range []string{"platform.registry.onprem.ai", "quay.io", "models.example.com"} {
		if _, err := os.Lstat(registryFile(machine, root, registry)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s's file is still there with an empty folder (%v)", registry, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(machine.Root, root, "platform.registry.onprem.ai")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the registry folder the platform made stays empty (%v), want it removed", err)
	}
	if content, err := os.ReadFile(operatorFile); err != nil || string(content) != "the operator's own\n" {
		t.Errorf("the operator's own file was touched: %q (%v)", content, err)
	}
}

// TestAMachineWithoutTheEnginesConfigurationFolderIsSkipped: no /etc/docker,
// no file and no failure, and the install says why.
func TestAMachineWithoutTheEnginesConfigurationFolderIsSkipped(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	docker.ReleaseImageReferences = releaseImageReferences
	writeTrustedFile(t, machine, "operator-ca.pem", testCertificate(t, "___probe___ operator authority"))
	var said []string
	installer.Say = func(format string, arguments ...any) {
		said = append(said, strings.TrimSpace(fmt.Sprintf(format, arguments...)))
	}
	sha := distribution.publish(t, "4.5.0")

	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(machine.Root, "/etc/docker")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("/etc/docker was created (%v)", err)
	}
	if !slices.ContainsFunc(said, func(line string) bool { return strings.HasPrefix(line, "/etc/docker does not exist on this machine") }) {
		t.Errorf("the install does not say why it wrote nothing: %q", said)
	}
}

// TestACertificateFileThatCannotBeWrittenStopsTheInstallBeforeThePull: a
// registry folder that is a link is never written through; the install stops
// with the path and the fix, before anything is pulled.
func TestACertificateFileThatCannotBeWrittenStopsTheInstallBeforeThePull(t *testing.T) {
	installer, machine, docker, distribution, _ := certsdMachine(t, false)
	root := filepath.Join(machine.Root, trustedauthorities.DockerCertificatesDirectory)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "quay.io")); err != nil {
		t.Fatal(err)
	}
	sha := distribution.publish(t, "4.5.0")

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha})

	var failure *Failure
	if !errors.As(err, &failure) || !failure.IsExpected || failure.Code != "registry-certificates-not-written" {
		t.Fatalf("want the expected refusal registry-certificates-not-written, got %v", err)
	}
	if !strings.HasPrefix(failure.Message, "Could not write /etc/docker/certs.d/quay.io/"+trustedauthorities.RegistryFileName+".") ||
		!strings.Contains(failure.Message, "Run sudo onprem-ai-ctl install again.") {
		t.Errorf("the refusal does not name the file and the fix:\n%s", failure.Message)
	}
	assertOperatorMessageLayout(t, failure.Message)
	if docker.Ran("pull") {
		t.Errorf("the images were pulled anyway: %v", docker.Calls)
	}
}

// TestTheUninstallRemovesOnlyThePlatformsCertificateFiles: both engines'
// certs.d lose the platform's files; the operator's own file and its folder
// stay, and so does the trusted folder.
func TestTheUninstallRemovesOnlyThePlatformsCertificateFiles(t *testing.T) {
	installer, machine, docker, distribution, _ := certsdMachine(t, false)
	sha := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	// A file a Podman run once wrote on the same machine.
	podmanRoot := filepath.Join(machine.Root, trustedauthorities.PodmanCertificatesDirectory)
	if err := os.MkdirAll(podmanRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := trustedauthorities.WriteRegistryFile(podmanRoot, "docker.io", []byte("a\n")); err != nil {
		t.Fatal(err)
	}
	operatorFile := filepath.Join(machine.Root, trustedauthorities.DockerCertificatesDirectory, "quay.io", "ca.crt")
	if err := os.WriteFile(operatorFile, []byte("the operator's own\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	uninstaller := Uninstaller{Layout: installer.Layout, Machine: machine.Machine, Stack: docker, Engine: installer.Engine}
	plan, err := uninstaller.Plan(false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(plan.Removed, "\n"), trustedauthorities.RegistryFileName) {
		t.Errorf("the plan does not say the certificate files go: %q", plan.Removed)
	}

	if err := uninstaller.Uninstall(context.Background(), plan); err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{
		registryFile(machine, trustedauthorities.DockerCertificatesDirectory, "platform.registry.onprem.ai"),
		registryFile(machine, trustedauthorities.DockerCertificatesDirectory, "quay.io"),
		registryFile(machine, trustedauthorities.PodmanCertificatesDirectory, "docker.io"),
	} {
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s is still there after the uninstall (%v)", path, err)
		}
	}
	if content, err := os.ReadFile(operatorFile); err != nil || string(content) != "the operator's own\n" {
		t.Errorf("the operator's own file was touched: %q (%v)", content, err)
	}
	if _, err := os.Stat(filepath.Join(machine.Root, installer.Layout.TrustedCertificateAuthoritiesDirectory(), "operator-ca.pem")); err != nil {
		t.Errorf("the trusted folder lost its file: %v", err)
	}
}

// TestTheUpdateJobLeavesTheCertificateFilesAsTheMachineWroteThem: the update
// job's container reaches neither the folder nor certs.d; it writes nothing
// there and says so. An update on the machine writes them before its pull.
func TestTheUpdateJobLeavesTheCertificateFilesAsTheMachineWroteThem(t *testing.T) {
	for _, inJob := range []bool{true, false} {
		name := "on the machine"
		if inJob {
			name = "in the update job"
		}
		t.Run(name, func(t *testing.T) {
			updater, machine, docker, next := installedForUpdate(t)
			docker.ReleaseImageReferences = releaseImageReferences
			if err := os.MkdirAll(filepath.Join(machine.Root, "/etc/docker"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeTrustedFile(t, machine, "operator-ca.pem", testCertificate(t, "___probe___ operator authority"))
			updater.InJob = inJob
			log := &strings.Builder{}
			updater.Log = log

			if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: next, UpdateRequestID: testRequestID}); err != nil {
				t.Fatal(err)
			}

			_, err := os.Stat(registryFile(machine, trustedauthorities.DockerCertificatesDirectory, "platform.registry.onprem.ai"))
			if written := err == nil; written == inJob {
				t.Errorf("the certificate file written: %v, want %v", written, !inJob)
			}
			saysSo := strings.Contains(log.String(), "stay as the last run on the machine wrote them: the update job cannot reach them.")
			if saysSo != inJob {
				t.Errorf("the update's log says the job skips the files: %v, want %v:\n%s", saysSo, inJob, log.String())
			}
		})
	}
}

// TestTheUpdateNamesTheTrustedFolderInTheEnvironment: a machine installed
// before .env named the folder gets the line from its next update; the
// update job adds it only when it is missing, and keeps a line a run on the
// machine wrote.
func TestTheUpdateNamesTheTrustedFolderInTheEnvironment(t *testing.T) {
	updater, machine, _, next := installedForUpdate(t)
	path := updater.Layout.EnvironmentFile()
	var kept []string
	for line := range strings.Lines(machine.read(t, path)) {
		if !strings.HasPrefix(line, TrustedCertificateAuthoritiesDirectoryVariable+"=") {
			kept = append(kept, line)
		}
	}
	if err := os.WriteFile(filepath.Join(machine.Root, path), []byte(strings.Join(kept, "")), 0o600); err != nil {
		t.Fatal(err)
	}
	updater.InJob = true

	if err := updater.Update(context.Background(), UpdateRequest{Release: "4.5.1", ManifestSHA256: next, UpdateRequestID: testRequestID}); err != nil {
		t.Fatal(err)
	}

	if !strings.Contains(machine.read(t, path), "\n"+TrustedCertificateAuthoritiesDirectoryVariable+"="+trustedauthorities.LinuxDirectory+"\n") {
		t.Errorf(".env does not name the Linux folder for an install directory in /opt:\n%s", machine.read(t, path))
	}
}

// TestDoctorNamesTheRegistriesWithACertificateFile: the doctor lists the
// registries whose certs.d folder holds the platform's file.
func TestDoctorNamesTheRegistriesWithACertificateFile(t *testing.T) {
	installer, machine, docker, distribution, _ := certsdMachine(t, false)
	sha := distribution.publish(t, "4.5.0")
	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}

	report := Doctor(context.Background(), docker, machine.Machine, installer.Layout, nil, &FakeKeeperUnit{})

	check := doctorResults(report.Checks)["image download certificates"]
	if !check.OK || check.Detail != trustedauthorities.RegistryFileName+" in /etc/docker/certs.d/<registry>/ for platform.registry.onprem.ai, quay.io" {
		t.Errorf("the doctor names the certificate files wrong: %+v", check)
	}
}
