// The runtime-neutral vocabulary every package outside this one reads: what
// the container runtime says about its daemon, its images, its containers,
// its networks and its events, and the one container this node starts that
// belongs to no replica. The names are the platform's own; the Docker words
// these values are decoded from live in the adapter files (engine.go,
// evidence.go, observations_docker.go) and nowhere else.

package containers

import (
	"slices"
	"time"
)

// DaemonVersion is what the runtime says about its own version: the API
// version it serves and its own release. An answer that carries no API
// version at all, or carries null, is said as such, because both most
// plausibly mean the socket does not answer as the runtime's API at all.
type DaemonVersion struct {
	// APIVersionReported is false when the answer carried no API version.
	APIVersionReported bool
	// APIVersionNull is true when the answer carried the API version as null.
	APIVersionNull bool
	// APIVersion is the API version as text; empty when the answer carried
	// null or an empty value.
	APIVersion string
	// ServerVersion is the runtime's own release; empty when not reported.
	ServerVersion string
}

// DaemonFacts are the facts about the runtime's daemon the node acts on: how
// a GPU reaches a container (the registered runtimes and the CDI spec
// directories), the host the daemon says it runs on, the security options
// it enforces, and where it keeps its images.
type DaemonFacts struct {
	// RegisteredRuntimes are the runtime names the daemon registers, sorted.
	RegisteredRuntimes []string
	// CDISpecDirectories are the directories the daemon reads Container
	// Device Interface specs from, in the daemon's order.
	CDISpecDirectories []string
	// ReadsCDISpecs says whether the daemon resolves a GPU requested by its
	// CDI name (Driver "cdi", nvidia.com/gpu=<UUID>): Docker when it names its
	// CDI spec directories, Podman always (it reads /etc/cdi and /var/run/cdi
	// and names none in its Docker-compatible answer).
	ReadsCDISpecs bool
	// LogDriver is the log driver a container's output is kept by on this
	// daemon: Docker's "local", or Podman's "k8s-file" ("local" is Docker's
	// alone). logConfigOf gives each its rotation, the same total on both.
	LogDriver string
	// OperatingSystem is the daemon's own description of its host.
	OperatingSystem string
	// SecurityOptions are the security options the daemon enforces, each in
	// the daemon's own "name=<option>" spelling.
	SecurityOptions []string
	// DataRootDirectory is the directory the daemon keeps its images and
	// containers in; empty when the answer named none as text.
	DataRootDirectory string
	// StorageDriver is the daemon's own name for the driver that stores its
	// images; StorageDriverType is the driver's own kind as the daemon
	// details it (a containerd snapshotter says so here). Each empty when
	// the daemon did not say.
	StorageDriver     string
	StorageDriverType string
	// DataRootDirectoryAnswer is what the answer carried instead of a data
	// root directory as text, rendered for an operator message ("<nil>" when
	// it carried none); empty when DataRootDirectory is set.
	DataRootDirectoryAnswer string
	// HTTPProxy, HTTPSProxy and NoProxy are the proxy settings the daemon
	// itself pulls images through, as GET /info reports them (Docker masks a
	// proxy password there; a reader still removes credentials before it
	// shows one). ProxySettingsReported is false when the answer carried
	// none of the three fields (Podman's answer has none), so an empty
	// setting is told apart from an unreported one.
	HTTPProxy             string
	HTTPSProxy            string
	NoProxy               string
	ProxySettingsReported bool
}

// RegistersRuntime says whether the daemon registers the named runtime.
func (f DaemonFacts) RegistersRuntime(name string) bool {
	return slices.Contains(f.RegisteredRuntimes, name)
}

// ImageRecord is what the runtime holds about one image it holds.
type ImageRecord struct {
	// RepoDigests are the registry digests the runtime recorded for the
	// image, each "<repository>@<digest>".
	RepoDigests []string
	// SizeBytes is the image's size as the runtime measured it; 0 when the
	// answer carried no usable number.
	SizeBytes uint64
}

// ContainerTop is the processes running in one container, as the runtime
// lists them: the column titles, and one row of values per process.
type ContainerTop struct {
	Titles    []string
	Processes [][]string
}

// ListedContainer is one container a listing answered, running or not.
type ListedContainer struct {
	ContainerID string
	// ContainerNames are the names the runtime holds the container under.
	ContainerNames []string
	// StateWord is the runtime's own state word (running, exited, ...).
	StateWord string
	// Labels are the labels whoever created the container wrote on it.
	Labels map[string]string
}

// ListedNetwork is one network a listing answered.
type ListedNetwork struct {
	NetworkID string
	Labels    map[string]string
}

// OwnedContainer is one container carrying this inference node's ownership
// labels: the startup sweep's view of it. Running is the runtime's own word
// for it, not a health verdict.
type OwnedContainer struct {
	ContainerID               string
	InferenceServiceReplicaID string
	ContainerName             string
	SpecFingerprint           string
	Running                   bool
}

// OwnedNetwork is one network carrying this inference node's ownership
// labels, with the replica its label names.
type OwnedNetwork struct {
	NetworkID                 string
	InferenceServiceReplicaID string
}

// ContainerMount is one mount of a container as the runtime reports it.
type ContainerMount struct {
	// Source is the host path; empty when the runtime reports none.
	Source      string
	Destination string
	// Type is the runtime's own word for the mount's kind (bind, volume,
	// tmpfs, ...).
	Type     string
	ReadOnly bool
}

// ContainerInspection is what the runtime says about one container right
// now, and its complete inspect document for an operator or an error report
// to read. A value the answer did not carry is the zero value, or nil where
// the zero would read as a real value.
type ContainerInspection struct {
	ContainerID string
	// ContainerName is the name the runtime holds the container under.
	ContainerName string
	// ImageReference is the image as the container's creator named it.
	ImageReference string
	// StateReported is false when the answer carried no state at all.
	StateReported bool
	// StateWord is the runtime's own state word (running, exited, ...).
	StateWord string
	Running   bool
	// StateError is the runtime's own error text for the container's last
	// start; empty when it reported none.
	StateError string
	// ExitCode is the last exit code; nil when the answer carried none.
	ExitCode *int
	// RestartCount is how often the runtime restarted the container; nil
	// when the answer carried none.
	RestartCount *int
	// StartedAt is when the container last started, in the runtime's own
	// spelling; empty when not reported.
	StartedAt string
	Labels    map[string]string
	Mounts    []ContainerMount
	// GPUDeviceIDs are the GPU device ids the container's device requests
	// name, as the runtime holds them (a CDI request names each GPU by its
	// qualified CDI name).
	GPUDeviceIDs []string

	// document is the runtime's complete answer, kept for DocumentJSON.
	document map[string]any
}

// RuntimeEvent is one event the runtime's daemon recorded.
type RuntimeEvent struct {
	// OccurredAt is when the daemon says it happened; nil when the event
	// carries no time.
	OccurredAt *time.Time
	// Type is the kind of object the event is about (container, network,
	// image, ...), Action what happened to it, ActorName the object's name;
	// each empty when the event did not say.
	Type      string
	Action    string
	ActorName string
	// ActorID is the object's full id, Signal the signal somebody sent a
	// container through the runtime (a kill event), ExitCode the exit code a
	// container ended with (a die event); each empty when the event did not
	// say.
	ActorID  string
	Signal   string
	ExitCode string
}

// ContainerLabel is one label: its name and its value.
type ContainerLabel struct {
	Name  string
	Value string
}

// ReadOnlyBind is one host path mounted read-only into a container.
type ReadOnlyBind struct {
	HostPath      string
	ContainerPath string
}

// LoopbackPort is one TCP container port published on the host's loopback
// address only.
type LoopbackPort struct {
	ContainerPort int
	HostPort      int
}

// NonReplicaContainer is one container this node starts that belongs to no
// replica (the GPU metrics exporter): its own name, the label its owner
// finds it by, its command, an optional read-only bind, an optional loopback
// port, and the GPUs it is given.
type NonReplicaContainer struct {
	ContainerName  string
	Image          string
	Command        []string
	OwnershipLabel ContainerLabel
	ReadOnlyBind   *ReadOnlyBind
	LoopbackPort   *LoopbackPort
	GPUs           GPUDeviceMapping
}
