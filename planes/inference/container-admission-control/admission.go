// The node configuration's admission check: the container create requests the
// lifecycle manager is allowed to make, field by field.
//
// The allowlist (main.go) decides which operations reach Docker; it cannot
// see what a request body asks for, and a create request's body can ask for a
// privileged container, the machine's namespaces or any host path. So every
// container create is read here first and forwarded only when it has the shape
// the lifecycle manager sends: the image and its command, environment and
// labels, ports bound to the loopback address, the node's own directories
// mounted, the reader group as the one supplementary group, GPUs, resource
// limits, log settings and the replica's own network.
// It is an allowlist of fields, not a list of forbidden ones: a field Docker
// adds later is refused until someone reviews it and adds it here. This is the
// enforcement behind "no privileged containers": the node's own service cannot
// create one through this proxy, even if it is compromised.
//
// The shape is the one the lifecycle manager builds in
// internal/containers/materialization.go (replicas), verification.go (the GPU
// check) and internal/dcgm/manager.go (the GPU metrics exporter); the tests
// replay one request of each.
package main

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/iouringseccomp"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/readergroup"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/systemtrees"
)

// admissionPolicy is what a create request may ask for on this machine.
type admissionPolicy struct {
	// serviceAccountUID is the inference node's service account. A container
	// may mount only what that account owns: the node's data directory (model
	// weights, deployment plans and their container files, the GPU metrics
	// exporter's counters) and a directory the model weights were moved to,
	// which an operator may put on any disk (onprem-ai-node cached-file-set-dir set) and
	// which belongs to the account too. A container given such a path receives
	// nothing the node's own service could not already read and write.
	serviceAccountUID int
	// refusedMountSources are the host trees no container may mount, whoever
	// owns them: the machine's root, its system and configuration trees,
	// Docker's own state. A second barrier beside the owner.
	refusedMountSources []string
	// resolve and ownerOf read the filesystem; the tests replace them.
	resolve func(path string) (string, error)
	ownerOf func(path string) (int, error)
	// readerGroupID answers the id of the reader group (readergroup.Name) on
	// this machine, and false when the machine has none. It is read at every
	// check, never taken from a request: the one supplementary group a
	// container may get is that group, which reads only what the service
	// account's mounts already give the container.
	readerGroupID func() (int, bool, error)
}

// defaultRefusedMountSources are the trees refused on Linux: the machine's own
// system trees, the one list the directory preparation refuses too.
var defaultRefusedMountSources = systemtrees.Linux

// The fields a create request's body may carry at the top level. Entrypoint
// is a deploy profile's compose entrypoint: like Cmd, it names what runs
// inside the container and grants nothing on the machine.
var allowedContainerFields = []string{
	"Image", "Entrypoint", "Cmd", "Env", "Labels", "ExposedPorts", "HostConfig", "NetworkingConfig",
	"AttachStdout", "AttachStderr",
}

// The HostConfig fields a create request may carry. Everything else (Privileged,
// CapAdd, PidMode, IpcMode, UTSMode, UsernsMode, CgroupnsMode, Sysctls,
// DeviceCgroupRules, VolumesFrom, Links, ...) is refused by name. SecurityOpt
// and Ulimits each carry one thing only (checkSecurityOptions, checkUlimits).
var allowedHostConfigFields = []string{
	"PortBindings", "Mounts", "Binds", "RestartPolicy", "ShmSize", "LogConfig", "NetworkMode",
	"Runtime", "DeviceRequests", "Devices",
	"NanoCpus", "Memory", "CpuShares", "MemoryReservation", "OomScoreAdj",
	"GroupAdd", "SecurityOpt", "Ulimits",
}

// lockedMemoryUlimitName is the one resource limit a container may set: how
// much memory it may lock, which an engine raises to register its io_uring
// buffers or to keep weights from being swapped. Locked memory still counts
// against the container's memory limit. Every other limit (open files,
// processes, core size, ...) stays the container engine's.
const lockedMemoryUlimitName = "memlock"

// unlimitedUlimit is how the Docker Engine API writes "no limit".
const unlimitedUlimit = -1

// The OOM score adjustments a container may ask for: from 0 (the kernel's
// default) up to 1000 (killed first). A replica's containers raise theirs, so
// the kernel stops a replica before the machine's own processes when memory
// runs out (internal/containers/materialization.go). A negative value would
// shield a container and make the kernel kill the machine's own processes
// first; the container engine, which runs as root, would grant it, so it is
// refused here.
const (
	minimumOOMScoreAdjustment = 0
	maximumOOMScoreAdjustment = 1000
)

// The host devices a container may receive: AMD's GPU devices, the only ones
// the lifecycle manager maps directly (NVIDIA GPUs arrive through a device
// request, below).
var allowedHostDevices = []string{"/dev/kfd", "/dev/dri"}

// The network modes a container may use: a network the node created for the
// replica (refused below when it names the host's or another container's), or
// Docker's default bridge.
var refusedNetworkModes = []string{"host", "none"}

// admissionRefusal is one refused field: what it was and why. Fix, when set,
// is the operator's next step, and the refusal is then laid out in keyword
// lines (what failed, Cause:, Fix:).
type admissionRefusal struct {
	Field  string
	Reason string
	Fix    string
}

func (r admissionRefusal) Error() string {
	if r.Fix != "" {
		return fmt.Sprintf("The inference node's container was not created: %s is refused.\nCause: %s\nFix:\n  1. %s", r.Field, r.Reason, r.Fix)
	}
	return fmt.Sprintf("this proxy creates only containers of the inference node's own shape; %s is refused: %s", r.Field, r.Reason)
}

// fixRestartForReaderGroup is the next step when a container asks for a
// supplementary group the reader group's id does not match: a start of the
// inference node creates the group again (directory preparation) and reads
// its id anew.
const fixRestartForReaderGroup = "Restart the inference node on its machine: sudo systemctl restart onprem-ai-inference-node. " +
	"The start creates the group " + readergroup.Name + " when it is missing and reads its id again. " +
	"When the refusal comes back after the restart, send the error report to support."

// checkContainerCreate answers nil for a body the lifecycle manager may send,
// and the first refused field otherwise.
func (p admissionPolicy) checkContainerCreate(body []byte) error {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return admissionRefusal{Field: "the request body", Reason: "it is not a JSON object: " + err.Error()}
	}
	if err := onlyFields("", request, allowedContainerFields); err != nil {
		return err
	}
	if raw, present := request["HostConfig"]; present {
		if err := p.checkHostConfig(raw); err != nil {
			return err
		}
	}
	if raw, present := request["NetworkingConfig"]; present {
		if err := checkNetworkingConfig(raw); err != nil {
			return err
		}
	}
	return nil
}

func (p admissionPolicy) checkHostConfig(raw json.RawMessage) error {
	var hostConfig map[string]json.RawMessage
	if err := json.Unmarshal(raw, &hostConfig); err != nil {
		return admissionRefusal{Field: "HostConfig", Reason: "it is not a JSON object"}
	}
	if err := onlyFields("HostConfig.", hostConfig, allowedHostConfigFields); err != nil {
		return err
	}
	checks := []func(map[string]json.RawMessage) error{
		checkNetworkMode, checkPortBindings, p.checkMounts, p.checkBinds, checkDevices, checkDeviceRequests, checkRuntime,
		checkOOMScoreAdjustment,
		p.checkGroupAdd,
		checkSecurityOptions, checkUlimits,
	}
	for _, check := range checks {
		if err := check(hostConfig); err != nil {
			return err
		}
	}
	return nil
}

// onlyFields refuses the first field outside allowed, in name order so the
// answer is the same every time.
func onlyFields(prefix string, object map[string]json.RawMessage, allowed []string) error {
	names := make([]string, 0, len(object))
	for name := range object {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !slices.Contains(allowed, name) {
			return admissionRefusal{Field: prefix + name, Reason: "the inference node never sends it"}
		}
	}
	return nil
}

func checkNetworkMode(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["NetworkMode"]
	if !present {
		return nil
	}
	var mode string
	if err := json.Unmarshal(raw, &mode); err != nil {
		return admissionRefusal{Field: "HostConfig.NetworkMode", Reason: "it is not a string"}
	}
	if slices.Contains(refusedNetworkModes, mode) || strings.HasPrefix(mode, "container:") {
		return admissionRefusal{Field: "HostConfig.NetworkMode", Reason: fmt.Sprintf("%q shares the machine's or another container's network", mode)}
	}
	return nil
}

// checkPortBindings accepts only bindings to the loopback address: a container
// is reached on this machine, never published on its network.
func checkPortBindings(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["PortBindings"]
	if !present || string(raw) == "null" {
		return nil
	}
	var bindings map[string][]struct {
		HostIP   string `json:"HostIp"`
		HostPort string `json:"HostPort"`
	}
	if err := json.Unmarshal(raw, &bindings); err != nil {
		return admissionRefusal{Field: "HostConfig.PortBindings", Reason: "it is not a map of port bindings"}
	}
	for port, list := range bindings {
		for _, binding := range list {
			address, err := netip.ParseAddr(binding.HostIP)
			if err != nil || !address.IsLoopback() {
				return admissionRefusal{Field: "HostConfig.PortBindings", Reason: fmt.Sprintf(
					"port %s is bound to %q; the inference node binds every port to the loopback address only", port, binding.HostIP)}
			}
		}
	}
	return nil
}

func (p admissionPolicy) checkMounts(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["Mounts"]
	if !present || string(raw) == "null" {
		return nil
	}
	var mounts []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &mounts); err != nil {
		return admissionRefusal{Field: "HostConfig.Mounts", Reason: "it is not a list of mounts"}
	}
	for _, mount := range mounts {
		if err := onlyFields("HostConfig.Mounts[].", mount, []string{"Type", "Source", "Target", "ReadOnly"}); err != nil {
			return err
		}
		var mountType, source string
		_ = json.Unmarshal(mount["Type"], &mountType)
		_ = json.Unmarshal(mount["Source"], &source)
		if mountType != "bind" {
			return admissionRefusal{Field: "HostConfig.Mounts[].Type", Reason: fmt.Sprintf(
				"%q; the inference node mounts only its own directories (bind)", mountType)}
		}
		if err := p.checkSource(source); err != nil {
			return err
		}
	}
	return nil
}

// checkBinds accepts the "source:target[:options]" form the GPU metrics
// exporter's counters file uses.
func (p admissionPolicy) checkBinds(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["Binds"]
	if !present || string(raw) == "null" {
		return nil
	}
	var binds []string
	if err := json.Unmarshal(raw, &binds); err != nil {
		return admissionRefusal{Field: "HostConfig.Binds", Reason: "it is not a list of strings"}
	}
	for _, bind := range binds {
		source, _, _ := strings.Cut(bind, ":")
		if err := p.checkSource(source); err != nil {
			return err
		}
	}
	return nil
}

// checkSource accepts an existing, clean absolute path that the inference
// node's service account owns, outside the refused trees, and never a socket.
// Docker follows symbolic links in a bind source, so the check is made on the
// path the links resolve to. A path spelled with dot segments or as a relative
// name (a named volume) is refused: what is checked must be what Docker mounts.
func (p admissionPolicy) checkSource(source string) error {
	if !filepath.IsAbs(source) || filepath.Clean(source) != source {
		return admissionRefusal{Field: "a mount source", Reason: fmt.Sprintf("%q is not a clean absolute path", source)}
	}
	resolved, err := p.resolve(source)
	if err != nil {
		return admissionRefusal{Field: "a mount source", Reason: fmt.Sprintf("%q cannot be resolved: %v", source, err)}
	}
	for _, candidate := range []string{source, resolved} {
		if strings.HasSuffix(candidate, ".sock") {
			return admissionRefusal{Field: "a mount source", Reason: fmt.Sprintf("%q is a socket; no container is given one", candidate)}
		}
		if refused, found := systemtrees.Find(p.refusedMountSources, candidate); found {
			return admissionRefusal{Field: "a mount source", Reason: fmt.Sprintf(
				"%q is in the machine's own system or configuration tree %s, which no inference node container mounts", candidate, refused)}
		}
	}
	owner, err := p.ownerOf(resolved)
	if err != nil {
		return admissionRefusal{Field: "a mount source", Reason: fmt.Sprintf("the owner of %q cannot be read: %v", resolved, err)}
	}
	if owner != p.serviceAccountUID {
		return admissionRefusal{Field: "a mount source", Reason: fmt.Sprintf(
			"%q belongs to user id %d, not to the inference node's service account (%d); a container mounts only the inference node's own files",
			resolved, owner, p.serviceAccountUID)}
	}
	return nil
}

// checkGroupAdd accepts one supplementary group: the reader group, by the id
// this machine gives it. Any other group (docker, the service account's own,
// root's, or several) would hand the container files or sockets the node's
// mounts do not, so it is refused. The id is read here, never from the
// request.
func (p admissionPolicy) checkGroupAdd(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["GroupAdd"]
	if !present || string(raw) == "null" {
		return nil
	}
	var groups []string
	if err := json.Unmarshal(raw, &groups); err != nil {
		return admissionRefusal{Field: "HostConfig.GroupAdd", Reason: "it is not a list of groups"}
	}
	if len(groups) == 0 {
		return nil
	}
	if p.readerGroupID == nil {
		return admissionRefusal{Field: "HostConfig.GroupAdd", Reason: "this machine has no group " + readergroup.Name + " to give a container",
			Fix: fixRestartForReaderGroup}
	}
	id, exists, err := p.readerGroupID()
	if err != nil {
		return admissionRefusal{Field: "HostConfig.GroupAdd", Reason: fmt.Sprintf(
			"the id of the group %s could not be read: %v", readergroup.Name, err), Fix: fixRestartForReaderGroup}
	}
	if !exists {
		return admissionRefusal{Field: "HostConfig.GroupAdd", Reason: fmt.Sprintf(
			"the container asks for the groups %q, and this machine has no group %s", groups, readergroup.Name),
			Fix: fixRestartForReaderGroup}
	}
	if len(groups) != 1 || groups[0] != strconv.Itoa(id) {
		return admissionRefusal{Field: "HostConfig.GroupAdd", Reason: fmt.Sprintf(
			"the container asks for the groups %q; a container gets only the group %s (id %d), which reads the files the inference node mounts into it",
			groups, readergroup.Name, id), Fix: fixRestartForReaderGroup}
	}
	return nil
}

func checkDevices(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["Devices"]
	if !present || string(raw) == "null" {
		return nil
	}
	var devices []struct {
		PathOnHost string `json:"PathOnHost"`
	}
	if err := json.Unmarshal(raw, &devices); err != nil {
		return admissionRefusal{Field: "HostConfig.Devices", Reason: "it is not a list of devices"}
	}
	for _, device := range devices {
		if !slices.Contains(allowedHostDevices, device.PathOnHost) {
			return admissionRefusal{Field: "HostConfig.Devices", Reason: fmt.Sprintf(
				"%q; the inference node passes through only GPU devices (%s)", device.PathOnHost, strings.Join(allowedHostDevices, ", "))}
		}
	}
	return nil
}

// checkDeviceRequests accepts GPU requests only: NVIDIA's runtime driver with
// the gpu capability, or CDI names of NVIDIA GPUs.
func checkDeviceRequests(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["DeviceRequests"]
	if !present || string(raw) == "null" {
		return nil
	}
	var requests []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &requests); err != nil {
		return admissionRefusal{Field: "HostConfig.DeviceRequests", Reason: "it is not a list of device requests"}
	}
	for _, request := range requests {
		if err := onlyFields("HostConfig.DeviceRequests[].", request, []string{"Driver", "DeviceIDs", "Capabilities"}); err != nil {
			return err
		}
		var driver string
		var deviceIDs []string
		var capabilities [][]string
		_ = json.Unmarshal(request["Driver"], &driver)
		_ = json.Unmarshal(request["DeviceIDs"], &deviceIDs)
		if raw, present := request["Capabilities"]; present {
			if err := json.Unmarshal(raw, &capabilities); err != nil {
				return admissionRefusal{Field: "HostConfig.DeviceRequests[].Capabilities", Reason: "it is not a list of capability lists"}
			}
		}
		switch driver {
		case "nvidia":
			for _, set := range capabilities {
				if !slices.Equal(set, []string{"gpu"}) {
					return admissionRefusal{Field: "HostConfig.DeviceRequests[].Capabilities", Reason: fmt.Sprintf(
						"%v; the inference node asks for GPUs only", set)}
				}
			}
		case "cdi":
			for _, id := range deviceIDs {
				if !strings.HasPrefix(id, "nvidia.com/gpu=") {
					return admissionRefusal{Field: "HostConfig.DeviceRequests[].DeviceIDs", Reason: fmt.Sprintf(
						"%q; the inference node asks for NVIDIA GPUs only", id)}
				}
			}
		default:
			return admissionRefusal{Field: "HostConfig.DeviceRequests[].Driver", Reason: fmt.Sprintf(
				"%q; the inference node asks for GPUs through nvidia or cdi only", driver)}
		}
	}
	return nil
}

func checkRuntime(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["Runtime"]
	if !present {
		return nil
	}
	var runtime string
	if err := json.Unmarshal(raw, &runtime); err != nil || (runtime != "nvidia" && runtime != "") {
		return admissionRefusal{Field: "HostConfig.Runtime", Reason: fmt.Sprintf("%s; the inference node uses only the nvidia runtime", raw)}
	}
	return nil
}

// checkSecurityOptions accepts one security option and no other: a seccomp
// filter that is Docker's default with the three io_uring calls allowed
// beside it (iouringseccomp), which a deploy profile ships as a file and the
// inference node sends as it is. It is compared as text, so
// "seccomp=unconfined", another filter, a label or apparmor option, or an
// admitted filter with one more call in it are all refused.
func checkSecurityOptions(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["SecurityOpt"]
	if !present {
		return nil
	}
	var options []string
	if err := json.Unmarshal(raw, &options); err != nil {
		return admissionRefusal{Field: "HostConfig.SecurityOpt", Reason: "it is not a list of strings"}
	}
	if len(options) != 1 || !iouringseccomp.AdmitsSecurityOption(options[0]) {
		return admissionRefusal{Field: "HostConfig.SecurityOpt", Reason: fmt.Sprintf(
			"%s; the inference node sends one security option only, a seccomp filter that is the container engine's default with the io_uring system calls allowed beside it",
			describeSecurityOptions(options))}
	}
	return nil
}

// describeSecurityOptions names what was sent without repeating a whole
// profile: each option up to its first 40 characters.
func describeSecurityOptions(options []string) string {
	if len(options) == 0 {
		return "an empty list"
	}
	described := make([]string, 0, len(options))
	for _, option := range options {
		if len(option) > 40 {
			option = option[:40] + "..."
		}
		described = append(described, fmt.Sprintf("%q", option))
	}
	return strings.Join(described, ", ")
}

// checkUlimits accepts one resource limit and no other: the locked-memory
// limit, soft and hard alike, unlimited or a number of bytes above zero.
func checkUlimits(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["Ulimits"]
	if !present {
		return nil
	}
	var limits []struct {
		Name string
		Soft *int64
		Hard *int64
	}
	if err := json.Unmarshal(raw, &limits); err != nil {
		return admissionRefusal{Field: "HostConfig.Ulimits", Reason: "it is not a list of resource limits"}
	}
	if len(limits) != 1 || limits[0].Name != lockedMemoryUlimitName {
		names := make([]string, 0, len(limits))
		for _, limit := range limits {
			names = append(names, fmt.Sprintf("%q", limit.Name))
		}
		named := "it is an empty list"
		if len(names) > 0 {
			named = "it names " + strings.Join(names, ", ")
		}
		return admissionRefusal{Field: "HostConfig.Ulimits", Reason: fmt.Sprintf(
			"%s; the inference node sets one resource limit only, %s (locked memory)",
			named, lockedMemoryUlimitName)}
	}
	soft, hard := limits[0].Soft, limits[0].Hard
	if soft == nil || hard == nil || *soft != *hard || (*soft != unlimitedUlimit && *soft <= 0) {
		return admissionRefusal{Field: "HostConfig.Ulimits", Reason: fmt.Sprintf(
			"%s; the locked-memory limit is one value for Soft and Hard, %d for no limit or a number of bytes above zero", raw, unlimitedUlimit)}
	}
	return nil
}

// checkOOMScoreAdjustment accepts an OOM score adjustment that only makes the
// container a likelier choice for the kernel's OOM killer, never a less likely
// one.
func checkOOMScoreAdjustment(hostConfig map[string]json.RawMessage) error {
	raw, present := hostConfig["OomScoreAdj"]
	if !present {
		return nil
	}
	var adjustment int
	if err := json.Unmarshal(raw, &adjustment); err != nil {
		return admissionRefusal{Field: "HostConfig.OomScoreAdj", Reason: fmt.Sprintf("%s is not a whole number", raw)}
	}
	if adjustment < minimumOOMScoreAdjustment || adjustment > maximumOOMScoreAdjustment {
		return admissionRefusal{Field: "HostConfig.OomScoreAdj", Reason: fmt.Sprintf(
			"%d; the inference node only raises a container's OOM score (%d to %d), so the kernel never stops the machine's own processes before it",
			adjustment, minimumOOMScoreAdjustment, maximumOOMScoreAdjustment)}
	}
	return nil
}

// checkNetworkingConfig accepts the replica network's aliases only.
func checkNetworkingConfig(raw json.RawMessage) error {
	var networking map[string]json.RawMessage
	if err := json.Unmarshal(raw, &networking); err != nil {
		return admissionRefusal{Field: "NetworkingConfig", Reason: "it is not a JSON object"}
	}
	if err := onlyFields("NetworkingConfig.", networking, []string{"EndpointsConfig"}); err != nil {
		return err
	}
	var endpoints map[string]map[string]json.RawMessage
	if err := json.Unmarshal(networking["EndpointsConfig"], &endpoints); err != nil {
		return admissionRefusal{Field: "NetworkingConfig.EndpointsConfig", Reason: "it is not a map of networks"}
	}
	for network, endpoint := range endpoints {
		if slices.Contains(refusedNetworkModes, network) {
			return admissionRefusal{Field: "NetworkingConfig.EndpointsConfig", Reason: fmt.Sprintf("%q is the machine's network", network)}
		}
		if err := onlyFields("NetworkingConfig.EndpointsConfig."+network+".", endpoint, []string{"Aliases"}); err != nil {
			return err
		}
	}
	return nil
}

// checkNetworkCreate accepts a plain bridge network with labels, the shape the
// node creates for each replica.
func checkNetworkCreate(body []byte) error {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return admissionRefusal{Field: "the request body", Reason: "it is not a JSON object: " + err.Error()}
	}
	if err := onlyFields("", request, []string{"Name", "Driver", "Labels"}); err != nil {
		return err
	}
	var driver string
	_ = json.Unmarshal(request["Driver"], &driver)
	if driver != "bridge" && driver != "" {
		return admissionRefusal{Field: "Driver", Reason: fmt.Sprintf("%q; the inference node creates bridge networks only", driver)}
	}
	return nil
}
