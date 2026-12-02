// Package containerinspect answers the control plane's ContainerInspectRequest
// (contracts/management.md): one container of a replica this inference node
// runs, read on request. The answer is the container runtime's inspect of it
// with every environment variable value redacted, the processes running in
// it, and one entry per mount joined with the node's own measurement of the
// host filesystem the mount's source lives on.
//
// The filesystem is measured from the operating system (the mount table and
// statfs), never through the container runtime: the runtime reports where a
// mount comes from, the node reports how full the disk under it is.
package containerinspect

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

// The refusal codes of ContainerInspectResult.error. Contract vocabulary: frozen.
const (
	containerNotFoundCode  = "container-inspect-container-not-found"
	runtimeUnreachableCode = "container-inspect-runtime-unreachable"
)

// redactedValue replaces every environment variable value in the container's
// environment.
const redactedValue = "<redacted>"

// containerReader is the part of the container runtime client an inspection
// reads (implemented by *containers.EngineClient).
type containerReader interface {
	InspectContainer(ctx context.Context, containerID string) (containers.ContainerInspection, error)
	TopContainer(ctx context.Context, containerID string) (containers.ContainerTop, error)
}

// hostFilesystem is the host filesystem one path lives on, as the operating
// system reports it.
type hostFilesystem struct {
	Device         string
	MountPoint     string
	TotalBytes     uint64
	AvailableBytes uint64
}

// filesystemMeasurer finds and measures the filesystem a host path lives on.
// Device and MountPoint may be set alongside an error when the filesystem was
// found but could not be measured.
type filesystemMeasurer func(ctx context.Context, hostPath string) (hostFilesystem, error)

// Dependencies are the seams an inspector is built with.
type Dependencies struct {
	// ReplicaOutputSources answers which containers a replica runs right now
	// (the replica reconciler's ReplicaOutputSources).
	ReplicaOutputSources func(inferenceServiceReplicaID string) reconciliation.ReplicaOutputSources
	// Containers reads the container runtime; nil on a node without one.
	Containers containerReader
	// MeasureFilesystem measures a mount source's filesystem; nil uses the
	// operating system's mount table and statfs.
	MeasureFilesystem filesystemMeasurer
}

// inspector answers container inspections.
type inspector struct {
	dependencies Dependencies
}

// New builds the inspection the node's connection to the control plane
// answers ContainerInspectRequest with.
func New(dependencies Dependencies) func(ctx context.Context, request *platformv1.ContainerInspectRequest) *platformv1.ContainerInspectResult {
	if dependencies.MeasureFilesystem == nil {
		dependencies.MeasureFilesystem = measureHostFilesystem
	}
	return (&inspector{dependencies: dependencies}).Inspect
}

// Inspect answers one request (request_id left empty; the caller fills it).
// Every failure is carried in the answer's error with its complete reason.
func (i *inspector) Inspect(ctx context.Context, request *platformv1.ContainerInspectRequest) *platformv1.ContainerInspectResult {
	replicaID := request.GetInferenceServiceReplicaId()
	containerName := request.GetContainerName()
	containerID, found := i.findContainer(replicaID, containerName)
	if !found {
		return failed(containerNotFoundCode, fmt.Sprintf(
			"This inference node runs no container %q for replica %s right now, so nothing was inspected. "+
				"The replica may have been stopped, redeployed, or moved to another inference node; "+
				"reload the replica's details and inspect the container it lists now.",
			containerName, replicaID))
	}
	if i.dependencies.Containers == nil {
		return failed(runtimeUnreachableCode, fmt.Sprintf(
			"This inference node has no connection to its container runtime, so container %q of replica %s "+
				"was not inspected. Check that Docker runs on the inference node, then try again.",
			containerName, replicaID))
	}
	inspect, err := i.dependencies.Containers.InspectContainer(ctx, containerID)
	if err != nil {
		return runtimeFailure(containerName, replicaID, err)
	}
	result := &platformv1.ContainerInspectResult{ObservedAt: timestamppb.Now()}
	if inspect.Running {
		// A stopped container runs no processes, and the runtime refuses to
		// list them: skipping the call is the same answer, an empty list.
		top, topErr := i.dependencies.Containers.TopContainer(ctx, containerID)
		if topErr != nil {
			return runtimeFailure(containerName, replicaID, topErr)
		}
		result.ProcessTitles = top.Titles
		for _, row := range top.Processes {
			result.Processes = append(result.Processes, &platformv1.ContainerProcessRow{Values: row})
		}
	}
	result.Mounts = i.mounts(ctx, inspect.Mounts)
	encoded, err := inspect.DocumentJSON(redactEnvironmentValue)
	if err != nil {
		// The inspect was decoded from JSON a moment ago; re-encoding it
		// cannot fail short of a defect, and the answer says so whole.
		return failed(runtimeUnreachableCode, fmt.Sprintf(
			"Could not encode the container runtime's inspect of container %q of replica %s: %v",
			containerName, replicaID, err))
	}
	result.InspectJson = string(encoded)
	return result
}

func (i *inspector) findContainer(replicaID, containerName string) (string, bool) {
	if i.dependencies.ReplicaOutputSources == nil || replicaID == "" || containerName == "" {
		return "", false
	}
	sources := i.dependencies.ReplicaOutputSources(replicaID)
	for _, container := range sources.Containers {
		if container.ContainerName == containerName && container.ContainerID != "" {
			return container.ContainerID, true
		}
	}
	return "", false
}

func runtimeFailure(containerName, replicaID string, err error) *platformv1.ContainerInspectResult {
	var notFound *containers.DockerNotFoundError
	if errors.As(err, &notFound) {
		return failed(containerNotFoundCode, fmt.Sprintf(
			"The container runtime on this inference node no longer holds container %q of replica %s (%v), "+
				"so nothing was inspected. The replica may be restarting; reload the replica's details and try again.",
			containerName, replicaID, err))
	}
	return failed(runtimeUnreachableCode, fmt.Sprintf(
		"The container runtime on this inference node did not answer the inspection of container %q of replica %s: %v. "+
			"Check that Docker runs on the inference node, then try again.",
		containerName, replicaID, err))
}

func failed(code, message string) *platformv1.ContainerInspectResult {
	return &platformv1.ContainerInspectResult{
		ObservedAt: timestamppb.Now(),
		Error:      &platformv1.ErrorDetail{Code: code, Message: message, Retryable: true},
	}
}

// redactEnvironmentValue replaces the value of one environment entry with
// redactedValue, keeping its name: an environment value is where a
// deployment's secrets live, and nothing an operator inspects needs them.
// An entry that is not text is replaced whole; a text entry without a value
// is kept.
func redactEnvironmentValue(entry string, isText bool) (string, bool) {
	if !isText {
		// Not the runtime's NAME=VALUE shape: nothing of it is kept.
		return redactedValue, true
	}
	name, _, hasValue := strings.Cut(entry, "=")
	if hasValue {
		return name + "=" + redactedValue, true
	}
	return "", false
}

func (i *inspector) mounts(ctx context.Context, runtimeMounts []containers.ContainerMount) []*platformv1.ContainerMount {
	mounts := make([]*platformv1.ContainerMount, 0, len(runtimeMounts))
	for _, runtimeMount := range runtimeMounts {
		source := runtimeMount.Source
		destination := runtimeMount.Destination
		mountType := runtimeMount.Type
		mount := &platformv1.ContainerMount{
			Source:      source,
			Destination: destination,
			ReadOnly:    runtimeMount.ReadOnly,
			Type:        mountType,
		}
		switch {
		case mountType == "tmpfs":
			mount.FilesystemError = "A tmpfs mount lives in the inference node's memory, not on a disk."
		case source == "":
			mount.FilesystemError = "The container runtime reports no host path for this mount."
		default:
			filesystem, err := i.dependencies.MeasureFilesystem(ctx, source)
			mount.FilesystemDevice = filesystem.Device
			mount.FilesystemMountPoint = filesystem.MountPoint
			if err != nil {
				mount.FilesystemError = err.Error()
			} else {
				mount.FilesystemTotalBytes = &filesystem.TotalBytes
				mount.FilesystemAvailableBytes = &filesystem.AvailableBytes
			}
		}
		mounts = append(mounts, mount)
	}
	return mounts
}

// mountTableEntry is one line of the operating system's mount table.
type mountTableEntry struct {
	Device     string
	MountPoint string
}

// filesystemOf finds the mount a host path lives on: the entry whose mount
// point is the longest prefix of the path. A later entry for the same mount
// point shadows an earlier one, as the kernel does. False when none matches.
func filesystemOf(hostPath string, table []mountTableEntry) (mountTableEntry, bool) {
	cleaned := filepath.Clean(hostPath)
	var best mountTableEntry
	found := false
	for _, entry := range table {
		if !pathIsUnder(cleaned, entry.MountPoint) {
			continue
		}
		if !found || len(entry.MountPoint) >= len(best.MountPoint) {
			best = entry
			found = true
		}
	}
	return best, found
}

func pathIsUnder(path, mountPoint string) bool {
	if mountPoint == "/" {
		return strings.HasPrefix(path, "/")
	}
	return path == mountPoint || strings.HasPrefix(path, mountPoint+"/")
}

// parseMountInfo reads /proc/<pid>/mountinfo: per line, the mount point is
// the fifth field and the mount source the second after the " - " separator.
// Lines that do not have that shape are skipped.
func parseMountInfo(content string) []mountTableEntry {
	var table []mountTableEntry
	for _, line := range strings.Split(content, "\n") {
		before, after, hasSeparator := strings.Cut(line, " - ")
		if !hasSeparator {
			continue
		}
		fields := strings.Fields(before)
		trailing := strings.Fields(after)
		if len(fields) < 5 || len(trailing) < 2 {
			continue
		}
		table = append(table, mountTableEntry{
			Device:     unescapeMountField(trailing[1]),
			MountPoint: unescapeMountField(fields[4]),
		})
	}
	return table
}

// unescapeMountField decodes the kernel's octal escapes (\040 for a space,
// \011, \012, \134) in a mount table field.
func unescapeMountField(field string) string {
	if !strings.Contains(field, `\`) {
		return field
	}
	var decoded strings.Builder
	for index := 0; index < len(field); index++ {
		if field[index] == '\\' && index+4 <= len(field) {
			if value, err := strconv.ParseUint(field[index+1:index+4], 8, 8); err == nil {
				decoded.WriteByte(byte(value))
				index += 3
				continue
			}
		}
		decoded.WriteByte(field[index])
	}
	return decoded.String()
}
