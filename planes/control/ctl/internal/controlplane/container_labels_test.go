package controlplane

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/selinuxrules"
)

// fakeLabels records what the installer asks of the machine's SELinux policy,
// and whether each folder existed when it did.
type fakeLabels struct {
	machine  *testMachine
	labelled []string
	existed  []bool
	removed  []string
	err      error
}

func (f *fakeLabels) Label(_ context.Context, directories ...string) error {
	f.labelled = append(f.labelled, directories...)
	for _, directory := range directories {
		f.existed = append(f.existed, f.machine.Exists(strings.TrimPrefix(directory, f.machine.Root)))
	}
	return f.err
}

func (f *fakeLabels) Remove(_ context.Context, directories ...string) error {
	f.removed = append(f.removed, directories...)
	return f.err
}

func (f *fakeLabels) on(paths ...string) []string {
	var want []string
	for _, path := range paths {
		want = append(want, f.machine.path(path))
	}
	return want
}

// TestTheInstallRecordsTheLabelRuleOfEveryFolderContainersRead: the secrets,
// the state, the certificate files and the trusted-certificate-authorities
// folder, each made before its rule is applied, and before anything starts.
func TestTheInstallRecordsTheLabelRuleOfEveryFolderContainersRead(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	docker.SELinux = true
	labels := &fakeLabels{machine: machine}
	installer.Labels = labels
	sha := distribution.publish(t, "4.5.0")

	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}

	layout := installer.Layout
	want := labels.on(layout.SecretsDirectory(), layout.StateDirectory(), layout.TLSDirectory(), layout.TrustedCertificateAuthoritiesDirectory())
	if !slices.Equal(labels.labelled, want) {
		t.Fatalf("labelled %v, want %v", labels.labelled, want)
	}
	if slices.Contains(labels.existed, false) {
		t.Fatalf("a folder was labelled before it existed: %v %v", labels.labelled, labels.existed)
	}
	if !docker.Ran("start") {
		t.Fatalf("the install did not start the control plane: %v", docker.Calls)
	}
}

// TestTheUpdateJobRecordsNoLabelRule: its container has no policy tools of
// the host; the install that came before recorded the rules.
func TestTheUpdateJobRecordsNoLabelRule(t *testing.T) {
	installer, machine, docker, _ := newTestInstaller(t)
	docker.SELinux = true
	labels := &fakeLabels{machine: machine}
	installer.Labels = labels
	installer.InJob = true
	if err := installer.labelForContainers(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(labels.labelled) != 0 {
		t.Fatalf("the update job labelled %v", labels.labelled)
	}
}

func TestAMachineWithoutSemanageIsToldWhichPackageToInstall(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	docker.SELinux = true
	installer.Labels = &fakeLabels{machine: machine, err: fmt.Errorf("listing: %w", selinuxrules.ErrNoSemanage)}
	sha := distribution.publish(t, "4.5.0")

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha})
	var failure *Failure
	if !errors.As(err, &failure) || !failure.IsExpected || failure.Code != "semanage-missing" ||
		!strings.Contains(failure.Message, "policycoreutils-python-utils") {
		t.Fatalf("want the expected refusal naming the package, got %v", err)
	}
	if docker.Ran("start") {
		t.Fatalf("the control plane started without its labels: %v", docker.Calls)
	}
}

func TestARuleThatCannotBeRecordedStopsTheInstallWithSemanagesWords(t *testing.T) {
	installer, machine, docker, distribution := newTestInstaller(t)
	docker.SELinux = true
	installer.Labels = &fakeLabels{machine: machine, err: errors.New("ValueError: SELinux policy is not managed or store cannot be accessed.")}
	sha := distribution.publish(t, "4.5.0")

	_, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha})
	if err == nil || !strings.Contains(err.Error(), "store cannot be accessed") {
		t.Fatalf("want semanage's own words, got %v", err)
	}
}

// TestAnEngineThatConfinesNoContainerNeedsNoRule: Docker's default reads every
// file whatever its label, so a machine without semanage installs.
func TestAnEngineThatConfinesNoContainerNeedsNoRule(t *testing.T) {
	installer, machine, _, distribution := newTestInstaller(t)
	labels := &fakeLabels{machine: machine, err: selinuxrules.ErrNoSemanage}
	installer.Labels = labels
	sha := distribution.publish(t, "4.5.0")

	if _, err := installer.Install(context.Background(), InstallOptions{Release: "4.5.0", ManifestSHA256: sha}); err != nil {
		t.Fatal(err)
	}
	if len(labels.labelled) != 0 {
		t.Fatalf("labelled %v for an engine that confines no container", labels.labelled)
	}
}

// TestTheRulesGoWithTheDataAndOnlyWithIt: an uninstall that keeps the data
// keeps its rules for the install that comes back to it; the trusted
// certificate authorities folder stays, so its rule does too.
func TestTheRulesGoWithTheDataAndOnlyWithIt(t *testing.T) {
	for _, removeData := range []bool{false, true} {
		uninstaller, machine, _ := installedForUninstall(t)
		labels := &fakeLabels{machine: machine}
		uninstaller.Labels = labels
		plan, err := uninstaller.Plan(removeData)
		if err != nil {
			t.Fatal(err)
		}
		if err := uninstaller.Uninstall(context.Background(), plan); err != nil {
			t.Fatal(err)
		}
		layout := uninstaller.Layout
		var want []string
		if removeData {
			want = labels.on(layout.SecretsDirectory(), layout.StateDirectory(), layout.TLSDirectory())
		}
		if !slices.Equal(labels.removed, want) {
			t.Errorf("remove data %v: removed the rules of %v, want %v", removeData, labels.removed, want)
		}
	}
}

func TestTheFoldersContainersReadAreInTheDataFolder(t *testing.T) {
	layout := Layout{Directory: testDirectory}
	for _, folder := range dataFoldersContainersRead(layout) {
		if filepath.Dir(folder) != layout.DataDirectory() {
			t.Errorf("%s is not a folder of the data folder %s", folder, layout.DataDirectory())
		}
	}
}
