// Package replicaoutput reads what a running replica's processes printed, once
// and with the time of every line, for the control plane's log read
// (HostLogReadRequest with HOST_LOG_INFERENCE_SERVICE_REPLICA_OUTPUT;
// contracts/management.md). It resolves the replica's processes as a console
// log follow does (internal/consolelogfollow) and follows nothing: a live
// follow drops lines a slow connection cannot take and cuts long ones, which
// a person watching accepts and evidence does not.
package replicaoutput

import (
	"context"
	"errors"
	"fmt"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/engines"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

// containerLogReader is the container engine's log read (implemented by
// *containers.EngineClient).
type containerLogReader interface {
	ReadContainerLogs(
		ctx context.Context, containerID string, window containers.ContainerLogWindow,
		onLine func(containers.TimedLogLine),
	) error
}

// Dependencies are the seams the reader is built with.
type Dependencies struct {
	// ReplicaOutputSources answers what a replica runs right now (the
	// replica reconciler's ReplicaOutputSources).
	ReplicaOutputSources func(inferenceServiceReplicaID string) reconciliation.ReplicaOutputSources
	// Containers reads a container's log; nil on a node that runs no
	// containers.
	Containers containerLogReader
}

// New builds the reader hostlog answers a replica's output with.
func New(dependencies Dependencies) hostlog.ReplicaOutputReader {
	return func(ctx context.Context, query hostlog.ReplicaOutputQuery, onLine func(hostlog.ReplicaOutputLine)) error {
		replicaID := query.InferenceServiceReplicaID
		sources := dependencies.ReplicaOutputSources(replicaID)
		switch {
		case !sources.Tracked:
			return &hostlog.ReplicaOutputUnavailableError{
				Cause: fmt.Sprintf("this inference node does not run replica %s: it was removed, or it was "+
					"never deployed here.", replicaID),
				Fix: []string{"Read the output of a replica that is deployed now, or this replica's deployment log."},
			}
		case sources.Engine != nil:
			return readEngine(sources.Engine, onLine)
		case len(sources.Containers) == 0:
			return &hostlog.ReplicaOutputUnavailableError{
				Cause: fmt.Sprintf("replica %s has nothing running on this inference node right now (it is "+
					"starting, stopping or stopped).", replicaID),
				Fix: []string{"Read the replica's deployment log, or read again once the replica runs."},
			}
		case dependencies.Containers == nil:
			return &hostlog.ReplicaOutputUnavailableError{
				Cause: fmt.Sprintf("replica %s runs containers, and this inference node has no connection to "+
					"its container engine.", replicaID),
				Fix: []string{"Check that Docker runs on the inference node, then read again."},
			}
		}
		return readContainers(ctx, dependencies.Containers, sources.Containers, query, onLine)
	}
}

func readEngine(engine reconciliation.EngineOutputFollower, onLine func(hostlog.ReplicaOutputLine)) error {
	lines, err := engine.RecentOutput()
	if errors.Is(err, engines.ErrOutputNotCaptured) {
		return &hostlog.ReplicaOutputUnavailableError{
			Cause: "the model's process was started before the inference node's software last restarted, and " +
				"the inference node holds the output only of processes it started itself.",
			Fix: []string{"Restart the replica, then read its output."},
		}
	}
	if err != nil {
		return fmt.Errorf("reading the engine's output failed: %w", err)
	}
	for _, line := range lines {
		onLine(hostlog.ReplicaOutputLine{At: line.At, ProcessName: reconciliation.EngineOutputSourceName, Text: line.Text})
	}
	return nil
}

func readContainers(
	ctx context.Context,
	reader containerLogReader,
	replicaContainers []reconciliation.ReplicaContainerOutput,
	query hostlog.ReplicaOutputQuery,
	onLine func(hostlog.ReplicaOutputLine),
) error {
	window := containers.ContainerLogWindow{Since: query.Since, Until: query.Until}
	if query.Until.IsZero() {
		// The container engine counts the newest lines before it looks at
		// the times, so the bound only holds for a window that ends now. A
		// window that ended earlier is read from its start, whatever came
		// after it.
		window.Tail = query.NewestLineCount
	}
	for _, container := range replicaContainers {
		err := reader.ReadContainerLogs(ctx, container.ContainerID, window, func(line containers.TimedLogLine) {
			onLine(hostlog.ReplicaOutputLine{At: line.At, ProcessName: container.ContainerName, Text: line.Text})
		})
		var gone *containers.DockerNotFoundError
		if errors.As(err, &gone) {
			return &hostlog.ReplicaOutputUnavailableError{
				Cause: fmt.Sprintf("the container %s was removed while its log was read: the replica is "+
					"stopping or restarting.", container.ContainerName),
				Fix: []string{"Read again once the replica runs, or read its deployment log."},
			}
		}
		if err != nil {
			return fmt.Errorf("reading the log of container %s failed: %w", container.ContainerName, err)
		}
	}
	return nil
}
