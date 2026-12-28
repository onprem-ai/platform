// The Docker adapter's decoding: Docker's JSON answers turned into the
// runtime-neutral values of observations.go, and the runtime-neutral
// requests turned into Docker's request JSON. Docker's field names live in
// this file, engine.go, evidence.go, gpu.go, materialization.go and the
// in-package executor, probe and verification, and nowhere else in the
// module (TestNoPackageOutsideTheAdapterReadsDockerFields).

package containers

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// decodeDaemonVersion reads Docker's GET /version answer.
func decodeDaemonVersion(payload map[string]any) DaemonVersion {
	version := DaemonVersion{}
	raw, present := payload["ApiVersion"]
	version.APIVersionReported = present
	version.APIVersionNull = present && raw == nil
	if raw != nil {
		version.APIVersion = fmt.Sprint(raw)
	}
	if serverVersion := payload["Version"]; serverVersion != nil {
		version.ServerVersion = fmt.Sprint(serverVersion)
	}
	return version
}

// decodeDaemonFacts reads Docker's GET /info answer.
func decodeDaemonFacts(payload map[string]any) DaemonFacts {
	facts := DaemonFacts{
		RegisteredRuntimes: sortedMapKeys(payload["Runtimes"]),
		CDISpecDirectories: stringList(payload["CDISpecDirs"]),
		SecurityOptions:    stringList(payload["SecurityOptions"]),
	}
	// Podman answers the Docker API with its own store under
	// /var/lib/containers, and resolves CDI device names from its fixed spec
	// directories though it lists none.
	facts.ReadsCDISpecs = len(facts.CDISpecDirectories) > 0 || isPodmanAnswer(payload)
	facts.LogDriver = "local"
	if isPodmanAnswer(payload) {
		facts.LogDriver = "k8s-file"
	}
	facts.OperatingSystem, _ = payload["OperatingSystem"].(string)
	facts.StorageDriver, _ = payload["Driver"].(string)
	statuses, _ := payload["DriverStatus"].([]any)
	for _, raw := range statuses {
		pair, _ := raw.([]any)
		if len(pair) == 2 && pair[0] == "driver-type" {
			facts.StorageDriverType, _ = pair[1].(string)
		}
	}
	for _, field := range []string{"HttpProxy", "HttpsProxy", "NoProxy"} {
		if _, reported := payload[field]; reported {
			facts.ProxySettingsReported = true
		}
	}
	facts.HTTPProxy, _ = payload["HttpProxy"].(string)
	facts.HTTPSProxy, _ = payload["HttpsProxy"].(string)
	facts.NoProxy, _ = payload["NoProxy"].(string)
	root, isText := payload["DockerRootDir"].(string)
	if isText && root != "" {
		facts.DataRootDirectory = root
	} else {
		facts.DataRootDirectoryAnswer = fmt.Sprintf("%v", dataRootDirectoryAnswer(payload["DockerRootDir"]))
	}
	return facts
}

// dataRootDirectoryAnswer renders a data root directory value that is not a
// usable string the way an operator message names it: a number without its
// fraction, anything else in its Go rendering, an absent value as nil.
func dataRootDirectoryAnswer(value any) any {
	if value == nil {
		return nil
	}
	if _, ok := value.(string); ok {
		return value
	}
	if number, ok := value.(float64); ok {
		return fmt.Sprintf("%v", math.Trunc(number))
	}
	return fmt.Sprintf("%v", value)
}

// decodeImageRecord reads Docker's GET /images/{name}/json answer.
func decodeImageRecord(payload map[string]any) ImageRecord {
	return ImageRecord{
		RepoDigests: stringList(payload["RepoDigests"]),
		SizeBytes:   nonNegativeWholeNumber(payload["Size"]),
	}
}

// nonNegativeWholeNumber is a JSON number as a size: a non-negative whole
// number, else 0 (a bool, a negative or a fractional value reads as 0).
func nonNegativeWholeNumber(value any) uint64 {
	switch size := value.(type) {
	case float64:
		if size >= 0 && size == math.Floor(size) {
			return uint64(size)
		}
	case int64:
		if size >= 0 {
			return uint64(size)
		}
	case int:
		if size >= 0 {
			return uint64(size)
		}
	case json.Number:
		if parsed, err := size.Int64(); err == nil && parsed >= 0 {
			return uint64(parsed)
		}
	}
	return 0
}

// decodeListedContainers reads Docker's GET /containers/json answer.
func decodeListedContainers(entries []map[string]any) []ListedContainer {
	listed := make([]ListedContainer, 0, len(entries))
	for _, entry := range entries {
		container := ListedContainer{
			ContainerNames: stringList(entry["Names"]),
			Labels:         stringMap(entry["Labels"]),
		}
		container.ContainerID, _ = entry["Id"].(string)
		container.StateWord, _ = entry["State"].(string)
		listed = append(listed, container)
	}
	return listed
}

// decodeListedNetworks reads Docker's GET /networks answer.
func decodeListedNetworks(entries []map[string]any) []ListedNetwork {
	listed := make([]ListedNetwork, 0, len(entries))
	for _, entry := range entries {
		network := ListedNetwork{Labels: stringMap(entry["Labels"])}
		network.NetworkID, _ = entry["Id"].(string)
		listed = append(listed, network)
	}
	return listed
}

// DecodeDockerContainerInspection reads one Docker GET
// /containers/{id}/json answer: the engine client's own decoding, and the
// way a test's fake runtime answers with a document Docker would send.
func DecodeDockerContainerInspection(document []byte) (ContainerInspection, error) {
	var payload map[string]any
	if err := json.Unmarshal(document, &payload); err != nil {
		return ContainerInspection{}, err
	}
	return containerInspectionOf(payload), nil
}

// containerInspectionOf reads one decoded container inspect document.
func containerInspectionOf(payload map[string]any) ContainerInspection {
	inspection := ContainerInspection{document: payload}
	inspection.ContainerID, _ = payload["Id"].(string)
	name, _ := payload["Name"].(string)
	inspection.ContainerName = strings.TrimPrefix(name, "/")
	inspection.RestartCount = optionalInt(payload["RestartCount"])
	config, _ := payload["Config"].(map[string]any)
	inspection.ImageReference, _ = config["Image"].(string)
	inspection.Labels = stringMap(config["Labels"])
	state, _ := payload["State"].(map[string]any)
	inspection.StateReported = state != nil
	inspection.StateWord, _ = state["Status"].(string)
	inspection.Running, _ = state["Running"].(bool)
	inspection.ExitCode = optionalInt(state["ExitCode"])
	inspection.StateError, _ = state["Error"].(string)
	inspection.StartedAt, _ = state["StartedAt"].(string)
	hostConfig, _ := payload["HostConfig"].(map[string]any)
	requests, _ := hostConfig["DeviceRequests"].([]any)
	for _, raw := range requests {
		request, _ := raw.(map[string]any)
		inspection.GPUDeviceIDs = append(inspection.GPUDeviceIDs, stringList(request["DeviceIDs"])...)
	}
	entries, _ := payload["Mounts"].([]any)
	for _, entry := range entries {
		fields, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		mount := ContainerMount{}
		mount.Source, _ = fields["Source"].(string)
		mount.Destination, _ = fields["Destination"].(string)
		mount.Type, _ = fields["Type"].(string)
		readWrite, _ := fields["RW"].(bool)
		mount.ReadOnly = !readWrite
		inspection.Mounts = append(inspection.Mounts, mount)
	}
	return inspection
}

// DocumentJSON is the runtime's complete inspect document as JSON, with
// every environment entry passed through redactEntry first: isText says
// whether the entry is text at all, and the entry is replaced by the
// answer only when replace is true. The inspection itself is left
// untouched.
func (i ContainerInspection) DocumentJSON(redactEntry func(entry string, isText bool) (replacement string, replace bool)) ([]byte, error) {
	document := i.document
	config, hasConfig := document["Config"].(map[string]any)
	entries, hasEnvironment := config["Env"].([]any)
	if hasConfig && hasEnvironment {
		redacted := make([]any, 0, len(entries))
		for _, entry := range entries {
			text, isText := entry.(string)
			if replacement, replace := redactEntry(text, isText); replace {
				redacted = append(redacted, replacement)
				continue
			}
			redacted = append(redacted, entry)
		}
		redactedConfig := make(map[string]any, len(config))
		for key, value := range config {
			redactedConfig[key] = value
		}
		redactedConfig["Env"] = redacted
		redactedDocument := make(map[string]any, len(document))
		for key, value := range document {
			redactedDocument[key] = value
		}
		redactedDocument["Config"] = redactedConfig
		document = redactedDocument
	}
	return json.Marshal(document)
}

// decodeRuntimeEvent reads one Docker daemon event.
func decodeRuntimeEvent(event map[string]any) RuntimeEvent {
	decoded := RuntimeEvent{}
	switch seconds := event["time"].(type) {
	case float64:
		moment := time.Unix(int64(seconds), 0).UTC()
		decoded.OccurredAt = &moment
	case int64:
		moment := time.Unix(seconds, 0).UTC()
		decoded.OccurredAt = &moment
	}
	decoded.Type, _ = event["Type"].(string)
	decoded.Action, _ = event["Action"].(string)
	if actor, ok := event["Actor"].(map[string]any); ok {
		decoded.ActorID, _ = actor["ID"].(string)
		if attributes, ok := actor["Attributes"].(map[string]any); ok {
			decoded.ActorName, _ = attributes["name"].(string)
			decoded.Signal, _ = attributes["signal"].(string)
			decoded.ExitCode, _ = attributes["exitCode"].(string)
		}
	}
	return decoded
}

// unreadableRuntimeEvent is the event a line of the daemon's event stream
// becomes when it cannot be read: the timeline never hides a gap.
func unreadableRuntimeEvent(action string, sinceUnixSeconds int64) RuntimeEvent {
	moment := time.Unix(sinceUnixSeconds, 0).UTC()
	return RuntimeEvent{OccurredAt: &moment, Type: "unparseable", Action: action}
}

// ContainerCreateRequest is one container create request, built only by
// this package (the replica materialization, the verification, a
// NonReplicaContainer); a caller hands it to the runtime as it is.
type ContainerCreateRequest struct {
	// containerName is the name the runtime gives the container; empty
	// lets the runtime choose one.
	containerName string
	body          map[string]any
}

// ContainerName is the name the runtime gives the container; empty when the
// runtime chooses one.
func (r ContainerCreateRequest) ContainerName() string { return r.containerName }

// MarshalJSON is the request body exactly as the runtime receives it: the
// container admission control's test data is written from it.
func (r ContainerCreateRequest) MarshalJSON() ([]byte, error) { return json.Marshal(r.body) }

// NetworkCreateRequest is one network create request, built only by this
// package (the replica materialization).
type NetworkCreateRequest struct {
	body map[string]any
}

// MarshalJSON is the request body exactly as the runtime receives it.
func (r NetworkCreateRequest) MarshalJSON() ([]byte, error) { return json.Marshal(r.body) }

// CreateRequest is the container create request that starts this container.
func (c NonReplicaContainer) CreateRequest() ContainerCreateRequest {
	hostConfig := c.GPUs.hostConfig()
	if c.ReadOnlyBind != nil {
		hostConfig["Binds"] = []string{fmt.Sprintf("%s:%s:ro", c.ReadOnlyBind.HostPath, c.ReadOnlyBind.ContainerPath)}
	}
	if c.LoopbackPort != nil {
		hostConfig["PortBindings"] = map[string]any{
			fmt.Sprintf("%d/tcp", c.LoopbackPort.ContainerPort): []any{map[string]any{
				"HostIp":   "127.0.0.1",
				"HostPort": fmt.Sprintf("%d", c.LoopbackPort.HostPort),
			}},
		}
	}
	return ContainerCreateRequest{
		containerName: c.ContainerName,
		body: map[string]any{
			"Image":      c.Image,
			"Labels":     map[string]any{c.OwnershipLabel.Name: c.OwnershipLabel.Value},
			"Cmd":        slices.Clone(c.Command),
			"HostConfig": hostConfig,
		},
	}
}

// sortedMapKeys is a JSON object's keys, sorted; nil for anything else.
func sortedMapKeys(raw any) []string {
	asMap, _ := raw.(map[string]any)
	keys := make([]string, 0, len(asMap))
	for key := range asMap {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// stringMap is a JSON object's text values; anything else is left out.
func stringMap(raw any) map[string]string {
	asMap, _ := raw.(map[string]any)
	result := make(map[string]string, len(asMap))
	for key, value := range asMap {
		if text, ok := value.(string); ok {
			result[key] = text
		}
	}
	return result
}

func stringList(raw any) []string {
	var result []string
	items, _ := raw.([]any)
	for _, item := range items {
		if text, ok := item.(string); ok {
			result = append(result, text)
		}
	}
	return result
}

// optionalInt is a JSON number as an int; nil when the value is absent or
// not a number.
func optionalInt(value any) *int {
	switch number := value.(type) {
	case float64:
		converted := int(number)
		return &converted
	case int:
		return &number
	case int64:
		converted := int(number)
		return &converted
	default:
		return nil
	}
}

// state is the inspect document's State object; nil when it carried none.
func (i ContainerInspection) state() map[string]any {
	state, _ := i.document["State"].(map[string]any)
	return state
}

// intOrZero is an optional number as an int, 0 when absent.
func intOrZero(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

// isPodmanAnswer says whether a GET /info answer is Podman's: its store root
// is containers/storage's, which Docker never uses.
func isPodmanAnswer(payload map[string]any) bool {
	root, _ := payload["DockerRootDir"].(string)
	return strings.HasSuffix(strings.TrimRight(root, "/"), "/containers/storage")
}
