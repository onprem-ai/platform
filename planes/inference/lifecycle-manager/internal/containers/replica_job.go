// The replica job container: a one-off container this node runs to its end
// on one replica's own network. It reaches the replica's containers by their
// names, exactly as the replica's own containers reach each other, and gets
// no GPU and no published port: only the cached file sets it reads, mounted
// read-only, and the reader group to read them with.

package containers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
)

// labelReplicaJobID names the job a container belongs to. The container
// carries the node's ownership label and deliberately not the replica's: the
// startup sweep groups containers by the replica label, and a replica with a
// container whose spec fingerprint does not match would be removed whole.
// Without the replica label, a job container left by a node restart is swept
// as the node's unlabeled debris and its replica is adopted as usual.
const labelReplicaJobID = "ai.onprem.inference-service-replica-job-id"

// replicaJobContainerNamePrefix starts the job container's
// name: one name per replica, so a leftover from a crash surfaces as a name
// conflict naming it instead of a second container hidden beside it.
const replicaJobContainerNamePrefix = "onprem-ai-replica-job-"

// ReplicaJobContainer is one job container: its image, its
// arguments (the image's entrypoint is the job), and the replica
// whose network it joins.
type ReplicaJobContainer struct {
	InferenceNodeID              string
	InferenceServiceReplicaID    string
	InferenceServiceReplicaJobID string
	Image                        string
	// Entrypoint replaces the image's own entrypoint; empty keeps it.
	Entrypoint  []string
	Command     []string
	Environment map[string]string
	// LogDriver is the daemon's log driver (DaemonFacts.LogDriver), the
	// same one the replica's own containers are kept by.
	LogDriver string
	// Mounts are the cached file sets the job reads, each bound read-only.
	Mounts []ReplicaJobMount
	// ReaderGroupID is the reader group's id on this machine, as a decimal
	// string: the job gets it as its one supplementary group, so it reads its
	// mounts whatever user its image runs as (the load generator runs as uid
	// 1000). Empty on a machine without the group, where the job gets none.
	ReaderGroupID string
}

// ReplicaJobMount is one host directory bound read-only into the job.
type ReplicaJobMount struct {
	HostPath      string
	ContainerPath string
}

// ContainerName is the job container's name on this node.
func (c ReplicaJobContainer) ContainerName() string {
	return replicaJobContainerNamePrefix + c.InferenceServiceReplicaID
}

// CreateRequest is the create request that starts the job. Its
// output is read through the log endpoint, so it needs no attached streams.
// The container has no restart policy: the node, not the daemon, decides
// when it ends.
func (c ReplicaJobContainer) CreateRequest() ContainerCreateRequest {
	network := networkName(c.InferenceServiceReplicaID)
	request := ContainerCreateRequest{
		containerName: c.ContainerName(),
		body: map[string]any{
			"Image": c.Image,
			"Cmd":   slices.Clone(c.Command),
			"Env":   environmentList(c.Environment),
			"Labels": map[string]any{
				LabelInferenceNodeID: c.InferenceNodeID,
				labelReplicaJobID:    c.InferenceServiceReplicaJobID,
			},
			"HostConfig": map[string]any{
				"NetworkMode":   network,
				"RestartPolicy": map[string]any{"Name": restartPolicyName},
				"LogConfig": map[string]any{
					"Type":   firstNonEmpty(c.LogDriver, "local"),
					"Config": map[string]any{"max-size": logMaxSize, "max-file": logMaxFile},
				},
			},
		},
	}
	if len(c.Mounts) > 0 {
		var mounts []any
		for _, mount := range c.Mounts {
			mounts = append(mounts, map[string]any{
				"Type": "bind", "Source": mount.HostPath, "Target": mount.ContainerPath, "ReadOnly": true,
			})
		}
		request.body["HostConfig"].(map[string]any)["Mounts"] = mounts
	}
	if c.ReaderGroupID != "" {
		request.body["HostConfig"].(map[string]any)["GroupAdd"] = []string{c.ReaderGroupID}
	}
	// Compose semantics: `entrypoint` replaces the image's own; left out, the
	// image's own stays.
	if len(c.Entrypoint) > 0 {
		request.body["Entrypoint"] = slices.Clone(c.Entrypoint)
	}
	return request
}

// ReplicaJobEngine is the part of the container runtime client a replica
// job needs. EngineClient implements it.
type ReplicaJobEngine interface {
	InspectImage(ctx context.Context, reference string) (ImageRecord, error)
	PullImage(ctx context.Context, reference string) ([]ImagePullEvent, error)
	DaemonFacts(ctx context.Context) (DaemonFacts, error)
	CreateContainer(ctx context.Context, request ContainerCreateRequest) (string, error)
	StartContainer(ctx context.Context, containerID string) error
	StopContainer(ctx context.Context, containerID string, timeoutSeconds float64) error
	RemoveContainer(ctx context.Context, containerID string, force bool) error
	InspectContainer(ctx context.Context, containerID string) (ContainerInspection, error)
	FollowContainerLogs(ctx context.Context, containerID string, tail int, onLine func(LogLine)) error
}

// replicaJobStopSeconds is how long a job has to end on its own after it is
// asked to stop (SIGTERM), before the runtime kills it.
const replicaJobStopSeconds = 10

// replicaJobLogHistoryLines is how many lines written before the follow
// attached it reads first: all of them, since the container is new.
const replicaJobLogHistoryLines = 1 << 20

// ReplicaJobExit is how a job container ended.
type ReplicaJobExit struct {
	ExitCode   int
	StateError string
	// Stopped is true when the run was stopped by its context (a cancel).
	Stopped bool
}

// RunReplicaJobContainer runs one job container to its end: the image is
// pulled when the daemon does not hold it, the container is created on the
// replica's network and started, every output line is handed to onLine as it
// arrives, and the container is removed whatever happened. Cancelling ctx
// stops the container (its output until it ends is still read) and the run
// returns with Stopped set. An error is a failure
// to run the container, with the daemon's complete reason; a non-zero exit
// is not an error, it is the exit.
func RunReplicaJobContainer(
	ctx context.Context,
	engine ReplicaJobEngine,
	container ReplicaJobContainer,
	onLine func(LogLine),
) (exit ReplicaJobExit, err error) {
	// Daemon calls that must finish even after a cancel (stop, inspect,
	// remove) run on a context that keeps ctx's values but not its end.
	cleanup := context.WithoutCancel(ctx)
	if _, inspectErr := engine.InspectImage(ctx, container.Image); inspectErr != nil {
		var notFound *DockerNotFoundError
		if !errors.As(inspectErr, &notFound) {
			return ReplicaJobExit{}, fmt.Errorf("could not check whether this node holds the job image %s: %w", container.Image, inspectErr)
		}
		if _, pullErr := engine.PullImage(ctx, container.Image); pullErr != nil {
			return ReplicaJobExit{}, fmt.Errorf("could not pull the job image %s: %w", container.Image, pullErr)
		}
	}
	if facts, factsErr := engine.DaemonFacts(ctx); factsErr == nil {
		container.LogDriver = facts.LogDriver
	} else {
		return ReplicaJobExit{}, fmt.Errorf("could not read the container runtime's facts before starting the job: %w", factsErr)
	}
	containerID, err := engine.CreateContainer(ctx, container.CreateRequest())
	if err != nil {
		return ReplicaJobExit{}, fmt.Errorf("could not create the job container %s: %w", container.ContainerName(), err)
	}
	defer func() {
		if removeErr := engine.RemoveContainer(cleanup, containerID, true); removeErr != nil {
			var notFound *DockerNotFoundError
			if !errors.As(removeErr, &notFound) {
				err = errors.Join(err, fmt.Errorf("could not remove the job container %s: %w", container.ContainerName(), removeErr))
			}
		}
	}()
	if err := engine.StartContainer(ctx, containerID); err != nil {
		return ReplicaJobExit{}, fmt.Errorf("could not start the job container %s: %w", container.ContainerName(), err)
	}
	// The log follow ends when the container exits (the daemon closes the
	// stream); a cancel stops the container, which ends it the same way, so
	// what the job prints while it stops is still read.
	stopped := make(chan struct{})
	followDone := make(chan error, 1)
	go func() {
		followDone <- engine.FollowContainerLogs(cleanup, containerID, replicaJobLogHistoryLines, onLine)
	}()
	var followErr error
	select {
	case followErr = <-followDone:
	case <-ctx.Done():
		close(stopped)
		if stopErr := engine.StopContainer(cleanup, containerID, replicaJobStopSeconds); stopErr != nil {
			var notFound *DockerNotFoundError
			if !errors.As(stopErr, &notFound) {
				return ReplicaJobExit{Stopped: true}, fmt.Errorf("could not stop the job container %s: %w", container.ContainerName(), stopErr)
			}
		}
		followErr = <-followDone
	}
	if followErr != nil {
		return ReplicaJobExit{}, fmt.Errorf("could not read the output of the job container %s: %w", container.ContainerName(), followErr)
	}
	inspection, err := engine.InspectContainer(cleanup, containerID)
	if err != nil {
		return ReplicaJobExit{}, fmt.Errorf("could not read how the job container %s ended: %w", container.ContainerName(), err)
	}
	exit = ReplicaJobExit{ExitCode: intOrZero(inspection.ExitCode), StateError: inspection.StateError}
	select {
	case <-stopped:
		exit.Stopped = true
	default:
	}
	return exit, nil
}

// environmentList is the environment in the runtime's NAME=value form, sorted
// so one job's request is always the same.
func environmentList(environment map[string]string) []string {
	entries := make([]string, 0, len(environment))
	for name, value := range environment {
		entries = append(entries, name+"="+value)
	}
	sort.Strings(entries)
	return entries
}
