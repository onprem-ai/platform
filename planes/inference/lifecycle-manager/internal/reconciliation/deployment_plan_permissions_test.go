package reconciliation

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/iouringseccomp"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
)

const testSeccompFilterPath = "container-files/seccomp-io-uring.json"

// planWithPermissions is the test plan whose engine names a seccomp filter
// file and asks for no limit on locked memory.
func planWithPermissions(t *testing.T) string {
	t.Helper()
	const old = "    shm_size: 16g\n"
	if !strings.Contains(planTestCompose, old) {
		t.Fatalf("the test plan has no %q", old)
	}
	return strings.Replace(planTestCompose, old,
		old+"    security_opt:\n      - seccomp=./"+testSeccompFilterPath+"\n    ulimits:\n      memlock: -1\n", 1)
}

// A service gets a seccomp filter and a locked-memory limit only when its own
// service states them: the helper beside the engine keeps a replica
// container's usual permissions.
func TestOnlyTheServiceThatAsksGetsASeccompFilterAndALockedMemoryLimit(t *testing.T) {
	specs, err := translatePlan(t, planWithPermissions(t), planTestMarker)
	if err != nil {
		t.Fatal(err)
	}
	engine, helper := containerNamed(t, specs, "engine"), containerNamed(t, specs, "helper")
	if engine.SeccompFilterPath != testSeccompFilterPath || engine.LockedMemoryLimitBytes != containers.UnlimitedLockedMemory {
		t.Errorf("engine: SeccompFilterPath = %q, LockedMemoryLimitBytes = %d; want %q and no limit",
			engine.SeccompFilterPath, engine.LockedMemoryLimitBytes, testSeccompFilterPath)
	}
	if engine.SeccompFilter != "" {
		t.Error("the compose file alone gave the engine a filter: only a file of the held plan, found to be admitted, may")
	}
	if helper.SeccompFilterPath != "" || helper.LockedMemoryLimitBytes != 0 {
		t.Errorf("helper: SeccompFilterPath = %q, LockedMemoryLimitBytes = %d; it asks for neither", helper.SeccompFilterPath, helper.LockedMemoryLimitBytes)
	}

	specs, err = translatePlan(t, planTestCompose, planTestMarker)
	if err != nil {
		t.Fatal(err)
	}
	if engine := containerNamed(t, specs, "engine"); engine.SeccompFilterPath != "" || engine.LockedMemoryLimitBytes != 0 {
		t.Errorf("a plan that asks for neither: SeccompFilterPath = %q, LockedMemoryLimitBytes = %d", engine.SeccompFilterPath, engine.LockedMemoryLimitBytes)
	}
}

// security_opt is Compose's switch for all of a container's confinement. One
// entry of one form is read; every other value is refused by name, above all
// the ones that switch a protection off.
func TestEverySecurityOptionButASeccompFilterFileOfThePlanIsRefused(t *testing.T) {
	for name, value := range map[string]string{
		"the filter switched off":      `["seccomp=unconfined"]`,
		"apparmor switched off":        `["apparmor=unconfined"]`,
		"SELinux labels switched off":  `["label=disable"]`,
		"new privileges allowed":       `["no-new-privileges:false"]`,
		"a file of the machine":        `["seccomp=/etc/docker/seccomp.json"]`,
		"a file outside the plan":      `["seccomp=./container-files/../../seccomp.json"]`,
		"a file beside the plan":       `["seccomp=./seccomp.json"]`,
		"a path that is not clean":     `["seccomp=./container-files/./seccomp.json"]`,
		"no file name":                 `["seccomp=./container-files/"]`,
		"Compose's older colon form":   `["seccomp:./container-files/seccomp-io-uring.json"]`,
		"the filter and a label":       `["seccomp=./container-files/seccomp-io-uring.json", "label=disable"]`,
		"an empty list":                `[]`,
		"a string":                     `seccomp=./container-files/seccomp-io-uring.json`,
		"the filter's content, inline": `['seccomp={"defaultAction":"SCMP_ACT_ALLOW"}']`,
	} {
		compose := strings.Replace(planTestCompose, "    shm_size: 16g\n", "    shm_size: 16g\n    security_opt: "+value+"\n", 1)
		_, err := translatePlan(t, compose, planTestMarker)
		if err == nil || !strings.Contains(err.Error(), "security_opt") {
			t.Errorf("%s: want a refusal naming security_opt, got %v", name, err)
		}
	}
}

// The file a plan names is read from the held plan and becomes the
// container's filter only when it is an admitted one byte for byte: a filter
// is a file a profile's author could change.
func TestOnlyAnAdmittedSeccompFilterOfTheHeldPlanReachesTheContainer(t *testing.T) {
	admitted := iouringseccomp.AdmittedFilters()[0]
	translate := func(t *testing.T) (*ReplicaSpec, *containerExecution) {
		t.Helper()
		spec := planTestSpec()
		execution, err := containersFromDeploymentPlan(t.Context(), spec, []byte(planWithPermissions(t)), planTestMarker)
		if err != nil {
			t.Fatal(err)
		}
		return spec, execution
	}
	reference := deploymentplans.Reference{
		Digest: "tree-test", FormatVersion: deploymentplans.FormatVersion,
		Files: []deploymentplans.File{{RelativePath: "compose.yaml"}, {RelativePath: testSeccompFilterPath}},
	}
	held := func(content []byte) func(deploymentplans.Reference, string) ([]byte, error) {
		return func(_ deploymentplans.Reference, relativePath string) ([]byte, error) {
			if relativePath != testSeccompFilterPath {
				t.Errorf("read %q, want the file the plan names", relativePath)
			}
			return content, nil
		}
	}

	spec, execution := translate(t)
	if err := readSeccompFilters(spec, reference, execution, held(admitted)); err != nil {
		t.Fatalf("an admitted filter must be read: %v", err)
	}
	for _, container := range execution.Containers {
		want := ""
		if container.Name == "engine" {
			want = string(admitted)
		}
		if container.SeccompFilter != want {
			t.Errorf("%s: its filter is %d bytes, want %d", container.Name, len(container.SeccompFilter), len(want))
		}
	}

	for name, content := range map[string][]byte{
		"a filter that allows every call":  []byte(`{"defaultAction":"SCMP_ACT_ALLOW"}`),
		"the admitted filter and one call": []byte(strings.Replace(string(admitted), `"io_uring_setup"`, `"io_uring_setup", "bpf"`, 1)),
		"an empty file":                    {},
	} {
		spec, execution := translate(t)
		err := readSeccompFilters(spec, reference, execution, held(content))
		var refused *specInvalidError
		if !errors.As(err, &refused) || !strings.Contains(err.Error(), testSeccompFilterPath) || !strings.Contains(err.Error(), "engine") {
			t.Errorf("%s: want a refusal naming the service and the file, got %v", name, err)
		}
		if len(fmt.Sprint(err)) > 700 {
			t.Errorf("%s: the refusal repeats the file (%d characters)", name, len(fmt.Sprint(err)))
		}
		if containerNamed(t, execution.Containers, "engine").SeccompFilter != "" {
			t.Errorf("%s: the refused file became the container's filter", name)
		}
	}

	spec, execution = translate(t)
	notListed := reference
	notListed.Files = []deploymentplans.File{{RelativePath: "compose.yaml"}}
	err := readSeccompFilters(spec, notListed, execution, func(deploymentplans.Reference, string) ([]byte, error) {
		t.Error("a file the plan does not list was read")
		return admitted, nil
	})
	if err == nil || !strings.Contains(err.Error(), "not among the plan's files") {
		t.Errorf("a plan without the file it names: got %v", err)
	}
}

// A plan's format says what it may hold: the two fields of format 8 in a plan
// that states an earlier format are refused by name.
func TestAnEarlierPlanFormatHoldsNeitherASeccompFilterNorALockedMemoryLimit(t *testing.T) {
	for field, addition := range map[string]string{
		"ulimits":      "    ulimits:\n      memlock: -1\n",
		"security_opt": "    security_opt:\n      - seccomp=./" + testSeccompFilterPath + "\n",
	} {
		compose := strings.Replace(planTestCompose, "    shm_size: 16g\n", "    shm_size: 16g\n"+addition, 1)
		spec := planTestSpec()
		spec.DeploymentPlan = &deploymentplans.Reference{FormatVersion: 5}
		_, err := containersFromDeploymentPlan(t.Context(), spec, []byte(compose), planTestMarker)
		if err == nil || !strings.Contains(err.Error(), field) || !strings.Contains(err.Error(), "format 5") {
			t.Errorf("%s in a format 5 plan: want a refusal naming it and the format, got %v", field, err)
		}
		spec.DeploymentPlan = &deploymentplans.Reference{FormatVersion: deploymentplans.FormatVersion}
		if _, err := containersFromDeploymentPlan(t.Context(), spec, []byte(compose), planTestMarker); err != nil {
			t.Errorf("%s in a plan of the newest format must run: %v", field, err)
		}
	}
}

// On a machine whose kernel refuses io_uring to containers, a replica whose
// filter allows it fails its start with the setting and the fix, before Docker is
// called; a replica that does not ask starts as before.
func TestAReplicaThatNeedsIOUringDoesNotStartWhereTheKernelRefusesIt(t *testing.T) {
	// Docker answers every call with an error: a start that reaches it fails
	// as a Docker failure, which tells the two outcomes apart.
	adapter := startAdapterOnFakeDocker(t, http.StatusInternalServerError, `{"message":"___probe___ docker was called"}`)
	adapter.ioUringSetting = func() (hardware.IOUringSetting, error) {
		return hardware.IOUringSetting{Disabled: "2", Group: "-1"}, nil
	}

	asking := containerAdapterSpec()
	asking.Containers.Containers[0].SeccompFilter = string(iouringseccomp.AdmittedFilters()[0])
	_, err := adapter.Start(context.Background(), asking, 1)
	var failure *containers.ExecutorError
	if !errors.As(err, &failure) || failure.Code != containers.ContainerStartFailedCode {
		t.Fatalf("Start() = %v, want a container start failure", err)
	}
	for _, want := range []string{"kernel.io_uring_disabled = 2", "kernel.io_uring_disabled = 0"} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the failure does not say %q:\n%s", want, failure.Message)
		}
	}
	if strings.Contains(failure.Message, "___probe___") {
		t.Errorf("Docker was called although the kernel refuses io_uring:\n%s", failure.Message)
	}

	_, err = adapter.Start(context.Background(), containerAdapterSpec(), 1)
	if !errors.As(err, &failure) || failure.Code != containers.DockerCallFailedCode {
		t.Fatalf("a replica with no seccomp filter of its own must reach Docker on the same machine, got %v", err)
	}

	adapter.ioUringSetting = func() (hardware.IOUringSetting, error) {
		return hardware.IOUringSetting{Disabled: "0", Group: "-1"}, nil
	}
	_, err = adapter.Start(context.Background(), asking, 1)
	if !errors.As(err, &failure) || failure.Code != containers.DockerCallFailedCode {
		t.Fatalf("where the kernel allows io_uring the replica must reach Docker, got %v", err)
	}
}

// On an engine that confines its containers with SELinux, a replica whose
// filter allows io_uring fails its start where the machine's policy refuses a
// confined container its io_uring, with the rule and how to load it. An
// engine that confines nothing is never the reason to ask, and neither is a
// replica without a filter.
func TestAReplicaThatNeedsIOUringDoesNotStartWhereSELinuxRefusesIt(t *testing.T) {
	refused := hardware.SELinuxIOUring{
		ProcessContext:     "system_u:system_r:container_t:s0",
		RingContext:        "system_u:object_r:io_uring_t:s0",
		RefusedPermissions: []string{"create", "read", "write", "getattr", "map"},
	}
	// A start that gets past the SELinux question fails on the GPU this node
	// does not have, which tells the two outcomes apart.
	asking := func() *ReplicaSpec {
		spec := containerAdapterSpec()
		spec.Containers.Containers[0].SeccompFilter = string(iouringseccomp.AdmittedFilters()[0])
		spec.Containers.Containers[0].Resources.GPUUUIDs = []string{"GPU-___probe___"}
		return spec
	}
	pastTheQuestion := func(t *testing.T, err error, what string) {
		t.Helper()
		var failure *containers.ExecutorError
		if !errors.As(err, &failure) || !strings.Contains(failure.Message, "GPU-___probe___") {
			t.Fatalf("%s: the start must go on to its GPUs, got %v", what, err)
		}
	}

	confining := startAdapterOnFakeDocker(t, http.StatusOK, `{"Runtimes":{"nvidia":{}},"SecurityOptions":["name=seccomp,profile=default","name=selinux"]}`)
	confining.ioUringSetting = func() (hardware.IOUringSetting, error) {
		return hardware.IOUringSetting{Disabled: "0", Group: "-1"}, nil
	}
	confining.selinuxIOUring = func() (hardware.SELinuxIOUring, error) { return refused, nil }
	_, err := confining.Start(context.Background(), asking(), 1)
	var failure *containers.ExecutorError
	if !errors.As(err, &failure) || failure.Code != containers.ContainerStartFailedCode {
		t.Fatalf("Start() = %v, want a container start failure", err)
	}
	for _, want := range []string{"SELinux", "(allow container_t io_uring_t (anon_inode (create read write getattr map)))", "semodule -i", "retry the replica"} {
		if !strings.Contains(failure.Message, want) {
			t.Errorf("the failure does not say %q:\n%s", want, failure.Message)
		}
	}

	confining.selinuxIOUring = func() (hardware.SELinuxIOUring, error) {
		return hardware.SELinuxIOUring{ProcessContext: refused.ProcessContext, RingContext: refused.RingContext}, nil
	}
	_, err = confining.Start(context.Background(), asking(), 1)
	pastTheQuestion(t, err, "a policy that allows the io_uring")

	confining.selinuxIOUring = func() (hardware.SELinuxIOUring, error) {
		return hardware.SELinuxIOUring{}, errors.New("___probe___ no answer")
	}
	_, err = confining.Start(context.Background(), asking(), 1)
	pastTheQuestion(t, err, "a policy that cannot be asked")

	confining.selinuxIOUring = func() (hardware.SELinuxIOUring, error) {
		t.Error("a replica without a seccomp filter asked the SELinux policy")
		return refused, nil
	}
	withoutFilter := asking()
	withoutFilter.Containers.Containers[0].SeccompFilter = ""
	_, err = confining.Start(context.Background(), withoutFilter, 1)
	pastTheQuestion(t, err, "a replica without a filter")

	unconfined := startAdapterOnFakeDocker(t, http.StatusOK, `{"Runtimes":{"nvidia":{}},"SecurityOptions":["name=seccomp,profile=builtin","name=cgroupns"]}`)
	unconfined.ioUringSetting = confining.ioUringSetting
	unconfined.selinuxIOUring = func() (hardware.SELinuxIOUring, error) {
		t.Error("an engine that does not confine its containers asked the SELinux policy")
		return refused, nil
	}
	_, err = unconfined.Start(context.Background(), asking(), 1)
	pastTheQuestion(t, err, "an engine without SELinux")
}
