// Package containers runs the inference node's containers, images and
// networks, and is the one place that speaks to the container runtime.
//
// Every other package talks to it through typed, runtime-neutral values
// (observations.go), never through the runtime's own JSON:
//
//   - DaemonVersion: the API version the daemon serves (APIVersion, with
//     APIVersionReported and APIVersionNull for an answer that carried none
//     or null) and its own release (ServerVersion).
//   - DaemonFacts: what the node acts on about the daemon: the registered
//     runtimes and CDI spec directories a GPU reaches a container through
//     (RegisteredRuntimes, CDISpecDirectories), the host it runs on
//     (OperatingSystem), the security options it enforces
//     (SecurityOptions), its image store (DataRootDirectory, or
//     DataRootDirectoryAnswer when the answer named none as text;
//     StorageDriver, StorageDriverType).
//   - ImageRecord: one image the runtime holds (RepoDigests, SizeBytes).
//   - ListedContainer, ListedNetwork: one listing entry (ContainerID or
//     NetworkID, ContainerNames, StateWord, Labels).
//   - OwnedContainer, OwnedNetwork: one object carrying this node's
//     ownership labels, the startup sweep's view (ContainerID or
//     NetworkID, InferenceServiceReplicaID, ContainerName, SpecFingerprint,
//     Running).
//   - ContainerInspection: what the runtime says about one container
//     (ContainerID, ContainerName, ImageReference, StateReported,
//     StateWord, Running, StateError, ExitCode, RestartCount, StartedAt,
//     Labels, Mounts, GPUDeviceIDs) and its complete inspect document for
//     an operator or an error report (DocumentJSON, environment values
//     redacted by the caller's rule).
//   - ContainerMount: one mount (Source, Destination, Type, ReadOnly).
//   - ContainerTop: the processes in one container (Titles, Processes).
//   - RuntimeEvent: one daemon event (OccurredAt, Type, Action, ActorName).
//   - ContainerStatus, PortAllocation: one replica container's state and
//     the ports it publishes, as the replica executor reports them.
//   - GPUDeviceMapping: how the GPUs one container was given reach it on
//     this daemon (GPUDeviceMappingFor; DeviceIDs), carried into a start
//     as it is.
//   - NonReplicaContainer: a container that belongs to no replica (the
//     GPU metrics exporter): ContainerName, Image, Command,
//     OwnershipLabel, ReadOnlyBind, LoopbackPort, GPUs; CreateRequest
//     turns it into the request the runtime receives.
//   - ContainerCreateRequest, NetworkCreateRequest: create requests only
//     this package builds; a caller hands them to the runtime unopened.
//
// Docker's words (its JSON field names, its request bodies, map[string]any
// from its answers) live only in the Docker adapter: the engine client
// (engine.go, evidence.go, follow.go), the decoders and request builders
// (observations_docker.go, gpu.go, materialization.go), and the in-package
// executor, probe and verification that read them. No exported function,
// method or field carries map[string]any, and no package outside this one
// reads or builds a Docker field: TestTheExportedSurfaceCarriesNoRawJSON
// and TestNoPackageOutsideTheAdapterReadsDockerFields (seam_test.go) fail
// the build's tests when either happens.
package containers
