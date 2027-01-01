// A deployment plan's compose file as the containers this node runs. The
// control plane renders the plan from a deploy profile — the operator's GPUs
// written in as device_ids, each weights volume resolved to its
// model_weight_directory — and this file reads it back: compose-go loads and
// schema-validates it, and the translation below accepts only the AI Deploy
// Compose subset, refusing any other key by name. The engine's log-phase
// markers are this node's knowledge, not the plan's: the plan names the
// engine (ai-deploy.yaml runtime.engine) and the table below says which log
// lines prove which phase.

package reconciliation

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/compose-spec/compose-go/v2/format"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/template"
	"github.com/compose-spec/compose-go/v2/types"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/iouringseccomp"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"go.yaml.in/yaml/v4"
	"maps"
	"math"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// deploymentPlanUnreadableCode is a held plan this node could not read back
// from its own data directory.
const deploymentPlanUnreadableCode = "inference-service-replica-deployment-plan-unreadable"

// envFileVersionDeletedCode is a replica pinned to an env file version an
// operator deleted: the bytes are gone, and a new version resolves it.
const envFileVersionDeletedCode = "inference-service-replica-env-file-version-deleted"

// envFilesUnwritableCode is a replica whose env files this node could not
// write to its own data directory.
const envFilesUnwritableCode = "inference-service-replica-env-files-unwritable"

// The plan's files this node reads, relative to the plan directory.
const (
	planComposePath             = "compose.yaml"
	planMarkerPath              = "ai-deploy.yaml"
	planContainerFilesDirectory = "container-files"
)

// planContainerFilesMountSource is the one host path a plan's compose file
// may bind into a container, read-only: the plan's container-files
// directory, written as Compose resolves it relative to the compose file.
const planContainerFilesMountSource = "./" + planContainerFilesDirectory

// planComposeProjectName is the project name compose-go loads the plan
// under. Nothing reads it: the containers are named by their services.
const planComposeProjectName = "deployment-plan"

// The health check cadence a plan's containers get. A compose file's own
// interval, timeout, retries and start_period are not read: the node runs
// one cadence for every container. The start period is the first 20 minutes
// after the container started. It covers a large model loading from disk
// before its server answers, and an engine that answers its first check and
// then goes silent while it finishes its start-up work on the first client
// requests: a READY replica is failed after 12 failed checks in a row inside
// the start period and after 6 later. A container that exited fails at once.
// An engine with a start deadline of its own (engineStartDeadlines) sets the
// start period of its service's health check instead.
const (
	planHealthCheckIntervalSeconds    = 10
	planHealthCheckTimeoutSeconds     = 5
	planHealthCheckStartPeriodSeconds = 1200
	planHealthCheckStartPeriodRetries = 12
	planHealthCheckRetries            = 6
)

// planHealthURLPattern is the URL a plan's health check curls: a plain
// http(s) URL with an optional port and a path.
var planHealthURLPattern = regexp.MustCompile(`^https?://[^/]+(:\d+)?(/.*)$`)

// planMaximumMemoryBytes is the largest memory size a container is given:
// the int64 Docker's own field carries.
const planMaximumMemoryBytes = math.MaxInt64

// engineLogPhaseMarkers are the log lines, per engine, that prove the
// engine's container entered a phase. A wrong MODEL_STARTING pattern costs
// that phase and nothing else (the replica still becomes READY when its
// health check passes); a FAILED pattern fails the replica with the matched
// line in the reason. A newly observed engine line, or a new engine, is an
// entry here.
var engineLogPhaseMarkers = map[string][]logPhaseMarker{
	"vllm": {
		{
			Phase:      phaseModelStarting,
			LogPattern: `Loading model weights took|Model loading took`,
			Stream:     containers.LogStreamUnspecified,
		},
		// vLLM's API server logs this exactly once, when its engine core
		// died during startup; nothing recovers from it in the same process.
		{
			Phase:      phaseFailed,
			LogPattern: `EngineCore failed to start`,
			Stream:     containers.LogStreamUnspecified,
		},
	},
	"sglang": {
		{
			Phase:      phaseModelStarting,
			LogPattern: `Load weight end\.`,
			Stream:     containers.LogStreamUnspecified,
		},
	},
}

// engineStartDeadline is an engine's own limit on its start: the variable
// that sets it in the engine's environment, and the engine's default.
type engineStartDeadline struct {
	Variable       string
	DefaultSeconds float64
}

// engineStartDeadlines are the engines that stop themselves when their start
// takes too long, keyed like engineLogPhaseMarkers. The engine service's start
// period is that deadline plus planEngineStartDeadlineMarginSeconds: one value,
// written in the profile, decides how long a start may take, and the engine's
// own error, with its log, comes before the node's health check gives up. A
// longer node start period would only wait for an engine that already exited.
var engineStartDeadlines = map[string]engineStartDeadline{
	// vLLM's front end waits this long for its engine core, then exits 1
	// ("Timed out waiting for engine core processes to start").
	"vllm": {Variable: "VLLM_ENGINE_READY_TIMEOUT_S", DefaultSeconds: 600},
}

// planEngineStartDeadlineMarginSeconds is how long after an engine's own start
// deadline the node's start period ends: time for the engine to report its
// timeout and exit.
const planEngineStartDeadlineMarginSeconds = 30

// engineStartPeriodSeconds is the start period an engine's own deadline sets,
// read from the container's environment; the engine's default when the
// variable is absent or not a whole number of seconds above 0 (the engine
// itself then either applies its default or refuses to start).
func engineStartPeriodSeconds(engine string, environment map[string]string) (float64, bool) {
	deadline, known := engineStartDeadlines[strings.ToLower(engine)]
	if !known {
		return 0, false
	}
	seconds := deadline.DefaultSeconds
	if value, err := strconv.Atoi(strings.TrimSpace(environment[deadline.Variable])); err == nil && value > 0 {
		seconds = float64(value)
	}
	return seconds + planEngineStartDeadlineMarginSeconds, true
}

// genericFailureLogPhaseMarkers follow every engine's own markers. An
// uncaught Python traceback on stderr is the engine process's final output
// — the log lines an engine prints for conditions it handled never look
// like it — so while the model is loading it proves the workload died.
var genericFailureLogPhaseMarkers = []logPhaseMarker{
	{
		Phase:      phaseFailed,
		LogPattern: `Traceback \(most recent call last\):`,
		Stream:     containers.LogStreamStderr,
	},
}

// The keys of the subset. Every other key is refused by name: the schema
// compose-go validates against accepts far more (privileged, ports,
// network_mode, build, ...), and none of it is a plan's to set.
//
// The top-level "name" is accepted and not read: a control plane of the same
// major version may still send it, and a node keeps running the plans it
// holds. The project name is always planComposeProjectName.
var (
	planTopLevelKeys          = []string{"name", "services", "volumes"}
	planServiceKeys           = []string{"image", "entrypoint", "command", "environment", "volumes", "expose", "healthcheck", "shm_size", "security_opt", "ulimits", "deploy", "x-ai-deploy", "env_file"}
	planUlimitsKeys           = []string{"memlock"}
	planEnvFileKeys           = []string{"path", "required"}
	planHealthCheckKeys       = []string{"test", "interval", "timeout", "retries", "start_period"}
	planDeployKeys            = []string{"resources"}
	planResourcesKeys         = []string{"reservations", "limits"}
	planReservationsKeys      = []string{"cpus", "memory", "devices"}
	planLimitsKeys            = []string{"cpus", "memory"}
	planDeviceRequestKeys     = []string{"driver", "count", "device_ids", "capabilities"}
	planServiceVolumeKeys     = []string{"type", "source", "target", "read_only", "volume"}
	planServiceExtensionKeys  = []string{"liveness"}
	planLivenessKeys          = []string{"service", "httpGet"}
	planLivenessHTTPGetKeys   = []string{"path", "port"}
	planVolumeDeclarationKeys = []string{"x-ai-deploy"}
	planVolumeExtensionKeys   = []string{"weights", "model_weight_directory"}
	// What compose-go writes for a short-syntax bind mount; no other bind
	// option is in the subset.
	planBindMountKeys = []string{"create_host_path"}
)

// planVolumeBinding is what one declared volume carries: a model weight
// directory.
type planVolumeBinding struct {
	modelWeightDirectory string
}

// planTranslation is one plan being read, with the replica it belongs to.
type planTranslation struct {
	spec *ReplicaSpec
}

// containersFromDeploymentPlan reads a held plan's compose file and marker
// into the replica's container execution: its containers and the engine the
// marker names. Every refusal is a *specInvalidError naming the service and
// the field.
func containersFromDeploymentPlan(ctx context.Context, spec *ReplicaSpec, composeFile, markerFile []byte) (*containerExecution, error) {
	translation := planTranslation{spec: spec}
	model, err := translation.load(ctx, composeFile)
	if err != nil {
		return nil, err
	}
	if err := translation.onlyKeys("the compose file", model, planTopLevelKeys); err != nil {
		return nil, err
	}
	services, err := translation.mapping("the compose file's services", model["services"])
	if err != nil {
		return nil, err
	}
	if len(services) == 0 {
		return nil, translation.refuse("the compose file declares no services")
	}
	volumes, err := translation.volumeBindings(model["volumes"])
	if err != nil {
		return nil, err
	}
	engine, err := translation.engine(markerFile)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(services))
	serviceFields := make(map[string]map[string]any, len(services))
	for name, value := range services {
		fields, err := translation.mapping(fmt.Sprintf("compose service %q", name), value)
		if err != nil {
			return nil, err
		}
		names = append(names, name)
		serviceFields[name] = fields
	}
	sort.Strings(names)
	upstreams, err := translation.gatewayUpstreams(names, serviceFields)
	if err != nil {
		return nil, err
	}
	httpService := upstreams.httpService
	engineService := translation.engineService(names, serviceFields, engine, httpService)
	containers := make([]ContainerSpec, 0, len(names))
	for _, name := range names {
		var markers []logPhaseMarker
		if name == engineService {
			markers = append(slices.Clone(engineLogPhaseMarkers[strings.ToLower(engine)]), genericFailureLogPhaseMarkers...)
		}
		container, err := translation.container(name, serviceFields[name], volumes,
			upstreams.exposures[name], markers)
		if err != nil {
			return nil, err
		}
		if name == engineService && container.healthCheck != nil {
			if seconds, ok := engineStartPeriodSeconds(engine, container.Environment); ok {
				container.healthCheck.StartPeriodSeconds = seconds
			}
		}
		containers = append(containers, *container)
	}
	if err := translation.checkLiveness(containers); err != nil {
		return nil, err
	}
	if err := checkContainers(spec.InferenceServiceReplicaID, containers); err != nil {
		return nil, err
	}
	return &containerExecution{Containers: containers, Engine: engine}, nil
}

// load runs compose-go over the file: YAML, interpolation, the compose
// schema. The plan is rendered with no variables left for the node to fill,
// so a variable compose-go looks up is refused by name; `$$` is the literal
// `$` a container's own shell expands.
func (t planTranslation) load(ctx context.Context, composeFile []byte) (map[string]any, error) {
	if err := t.checkMountTargetsOnce(composeFile); err != nil {
		return nil, err
	}
	var unsetVariables []string
	model, err := loader.LoadModelWithContext(ctx, types.ConfigDetails{
		ConfigFiles: []types.ConfigFile{{Filename: planComposePath, Content: composeFile}},
		Environment: types.Mapping{},
	}, func(options *loader.Options) {
		options.SkipNormalization = true
		options.SkipInclude = true
		options.SkipExtends = true
		options.ResolvePaths = false
		options.SkipResolveEnvironment = true
		options.SkipResolveLabels = true
		options.SetProjectName(planComposeProjectName, true)
		options.Interpolate.LookupValue = func(name string) (string, bool) {
			unsetVariables = append(unsetVariables, name)
			return "", false
		}
		options.Interpolate.Substitute = func(text string, mapping template.Mapping) (string, error) {
			return template.SubstituteWithOptions(text, mapping, template.WithoutLogging)
		}
	})
	if err != nil {
		return nil, t.refuse(fmt.Sprintf("the compose file is not a valid compose file: %v", err))
	}
	if len(unsetVariables) > 0 {
		slices.Sort(unsetVariables)
		return nil, t.refuse(fmt.Sprintf(
			"the compose file uses the variables %s, which the plan does not set; a value the "+
				"container's own shell expands is written with $$",
			quotedNames(slices.Compact(unsetVariables))))
	}
	return model, nil
}

// checkMountTargetsOnce refuses a service mounting two volumes at one
// container path, or naming one env file twice. It reads the file as
// written, because compose-go applies Compose's merge rules — the last entry
// per target wins, a repeated env_file entry is dropped — and would hand the
// translation one entry where the plan states two, silently dropping the
// other. The target is read with compose-go's own volume parser.
func (t planTranslation) checkMountTargetsOnce(composeFile []byte) error {
	var file struct {
		Services map[string]struct {
			Volumes  []any `yaml:"volumes"`
			EnvFiles any   `yaml:"env_file"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(composeFile, &file); err != nil {
		return t.refuse(fmt.Sprintf("the compose file is not a valid compose file: %v", err))
	}
	for _, name := range slices.Sorted(maps.Keys(file.Services)) {
		envFileEntries, _ := file.Services[name].EnvFiles.([]any)
		envFileNames := map[string]bool{}
		for _, entry := range envFileEntries {
			envFileName, _ := entry.(string)
			if long, isLong := entry.(map[string]any); isLong {
				envFileName, _ = long["path"].(string)
			}
			if envFileNames[envFileName] {
				return t.refuse(fmt.Sprintf("compose service %q env_file names %q twice", name, envFileName))
			}
			envFileNames[envFileName] = true
		}
		seen := map[string]string{}
		for _, entry := range file.Services[name].Volumes {
			var source, target string
			switch mount := entry.(type) {
			case string:
				parsed, err := format.ParseVolume(mount)
				if err != nil {
					return t.refuse(fmt.Sprintf("compose service %q volume %q is not a volume: %v", name, mount, err))
				}
				source, target = parsed.Source, parsed.Target
			case map[string]any:
				source, _ = mount["source"].(string)
				target, _ = mount["target"].(string)
			default:
				continue
			}
			if earlier, twice := seen[target]; twice {
				return t.refuse(fmt.Sprintf(
					"compose service %q mounts %q twice (%q and %q); two volumes cannot share one container path",
					name, target, earlier, source))
			}
			seen[target] = source
		}
	}
	return nil
}

// engine is the marker's runtime.engine: the engine whose log lines the
// node matches. A marker without one gets only the generic markers.
func (t planTranslation) engine(markerFile []byte) (string, error) {
	var marker struct {
		Runtime struct {
			Engine string `yaml:"engine"`
		} `yaml:"runtime"`
	}
	if err := yaml.Unmarshal(markerFile, &marker); err != nil {
		return "", t.refuse(fmt.Sprintf("%s is not valid YAML: %v", planMarkerPath, err))
	}
	return marker.Runtime.Engine, nil
}

// volumeBindings is every declared volume's x-ai-deploy binding. A declared
// volume without one is refused only when a service mounts it.
func (t planTranslation) volumeBindings(value any) (map[string]planVolumeBinding, error) {
	declarations, err := t.optionalMapping("the compose file's volumes", value)
	if err != nil {
		return nil, err
	}
	bindings := map[string]planVolumeBinding{}
	for name, declarationValue := range declarations {
		context := fmt.Sprintf("volume %q", name)
		declaration, err := t.optionalMapping(context, declarationValue)
		if err != nil {
			return nil, err
		}
		if err := t.onlyKeys(context, declaration, planVolumeDeclarationKeys); err != nil {
			return nil, err
		}
		if declaration["x-ai-deploy"] == nil {
			continue
		}
		extension, err := t.mapping(context+" x-ai-deploy", declaration["x-ai-deploy"])
		if err != nil {
			return nil, err
		}
		if err := t.onlyKeys(context+" x-ai-deploy", extension, planVolumeExtensionKeys); err != nil {
			return nil, err
		}
		if _, hasWeights := extension["weights"]; !hasWeights {
			return nil, t.refuse(fmt.Sprintf("%s x-ai-deploy binds no 'weights: <role>'", context))
		}
		directory, ok := extension["model_weight_directory"].(string)
		if !ok || directory == "" {
			return nil, t.refuse(fmt.Sprintf(
				"%s binds weights role %v but names no model_weight_directory; the control plane "+
					"resolves every weights role when it renders the plan", context, extension["weights"]))
		}
		if err := validateModelWeightDirectory(t.spec.InferenceServiceReplicaID, directory); err != nil {
			return nil, err
		}
		if !slices.Contains(t.spec.ModelWeightDirectories, directory) {
			return nil, t.refuse(fmt.Sprintf(
				"%s mounts the model weight directory %q, which is not in the replica's "+
					"model_weight_directories %v", context, directory, t.spec.ModelWeightDirectories))
		}
		bindings[name] = planVolumeBinding{modelWeightDirectory: directory}
	}
	return bindings, nil
}

// planGatewayUpstreams is what the replica spec's gateway upstreams decide for
// the plan: the first service (in name order) the API gateway sends client
// requests to, which the engine's markers belong to when no image names the
// engine; and each service's port exposures (a port the spec names for
// requests is GATEWAY, for engine events BYTE_STREAM; every other exposed
// port is reachable only by the replica's own containers).
type planGatewayUpstreams struct {
	httpService string
	exposures   map[string]map[uint32]platformv1.IngressExposure
}

// gatewayUpstreams checks the spec's gateway upstreams against the plan's
// services: each names a service of the compose file and a port that service
// lists in 'expose', one port is reached either for requests or for events,
// and at least one carries requests.
func (t planTranslation) gatewayUpstreams(names []string, services map[string]map[string]any) (planGatewayUpstreams, error) {
	result := planGatewayUpstreams{exposures: map[string]map[uint32]platformv1.IngressExposure{}}
	exposedBy := map[string][]uint32{}
	for _, name := range names {
		exposed, err := t.exposedPorts(fmt.Sprintf("compose service %q", name), services[name]["expose"])
		if err != nil {
			return result, err
		}
		exposedBy[name] = exposed
	}
	declare := func(upstream GatewayUpstream, exposure platformv1.IngressExposure, use string) error {
		exposed, known := exposedBy[upstream.Container]
		if !known {
			return t.refuse(fmt.Sprintf(
				"the replica's %s gateway upstream names the container %q, which the compose file does not declare",
				use, upstream.Container))
		}
		if !slices.Contains(exposed, upstream.Port) {
			return t.refuse(fmt.Sprintf(
				"the replica's %s gateway upstream names port %d of %q, which that service does not list in 'expose'",
				use, upstream.Port, upstream.Container))
		}
		exposures := result.exposures[upstream.Container]
		if exposures == nil {
			exposures = map[uint32]platformv1.IngressExposure{}
			result.exposures[upstream.Container] = exposures
		}
		if previous, seen := exposures[upstream.Port]; seen && previous != exposure {
			return t.refuse(fmt.Sprintf(
				"port %d of %q is named both for client requests and for engine events; one port carries one of them",
				upstream.Port, upstream.Container))
		}
		exposures[upstream.Port] = exposure
		return nil
	}
	for _, upstream := range t.spec.HTTPUpstreams() {
		if err := declare(upstream, platformv1.IngressExposure_INGRESS_EXPOSURE_GATEWAY, "client request"); err != nil {
			return result, err
		}
	}
	for _, upstream := range t.spec.ByteStreamUpstreams {
		if err := declare(upstream, platformv1.IngressExposure_INGRESS_EXPOSURE_BYTE_STREAM, "engine event"); err != nil {
			return result, err
		}
	}
	for _, name := range names {
		for _, exposure := range result.exposures[name] {
			if exposure == platformv1.IngressExposure_INGRESS_EXPOSURE_GATEWAY {
				result.httpService = name
				break
			}
		}
		if result.httpService != "" {
			break
		}
	}
	if result.httpService == "" {
		return result, t.refuse(
			"the replica names no port for client requests; its deploy profile names at least one (the container and port of an API)")
	}
	return result, nil
}

// engineService is the service the engine's markers belong to: the one
// service whose image names the engine, else the first service with an
// http gateway upstream.
func (t planTranslation) engineService(names []string, services map[string]map[string]any, engine, httpService string) string {
	if engine == "" {
		return httpService
	}
	var candidates []string
	for _, name := range names {
		image, _ := services[name]["image"].(string)
		repository, _, _ := strings.Cut(image, "@")
		if strings.Contains(strings.ToLower(repository), strings.ToLower(engine)) {
			candidates = append(candidates, name)
		}
	}
	if len(candidates) == 1 {
		return candidates[0]
	}
	return httpService
}

// container is one compose service as one container of the replica. What
// the subset reads and deliberately does not: the health check's URL but
// not its timings (the node runs one cadence), shm_size as the container's
// shared memory size (the node's own default only when the service sets none),
// and no restart policy (replacing a replica is the node's).
func (t planTranslation) container(
	name string,
	service map[string]any,
	volumes map[string]planVolumeBinding,
	exposures map[uint32]platformv1.IngressExposure,
	markers []logPhaseMarker,
) (*ContainerSpec, error) {
	context := fmt.Sprintf("compose service %q", name)
	if !safeContainerNamePattern.MatchString(name) {
		return nil, t.refuse(fmt.Sprintf(
			"%s has a name that is not a safe container name; it must match %s", context, safeContainerNamePattern))
	}
	if err := t.onlyKeys(context, service, planServiceKeys); err != nil {
		return nil, err
	}
	image, ok := service["image"].(string)
	if !ok || image == "" {
		return nil, t.refuse(context + " names no image")
	}
	// The image's identity is its tagged reference: "<repository>:<tag>",
	// with or without "@<digest>". A digest pins it here; without one the
	// image is the one the control plane names by its tag only, and this
	// node runs the digest it resolved that tag to (the model images loop
	// keeps it). Either way the revision must desire that identity, which
	// the replica's cross-check (pinnedFor) refuses by name otherwise.
	modelImageID, digest, pinned := strings.Cut(image, "@")
	if modelImageID == "" || (pinned && digest == "") {
		return nil, t.refuse(fmt.Sprintf(
			"%s image %q is not an image reference; model images are <repository>:<tag>, optionally pinned as <repository>:<tag>@sha256:<hex>", context, image))
	}
	// Compose semantics: `entrypoint` replaces the image's own entrypoint,
	// `command` is its arguments. Without `entrypoint` the image's own stays.
	entrypoint, err := t.strings(context+" entrypoint", service["entrypoint"])
	if err != nil {
		return nil, err
	}
	command, err := t.strings(context+" command", service["command"])
	if err != nil {
		return nil, err
	}
	environment, err := t.environment(context, service["environment"])
	if err != nil {
		return nil, err
	}
	envFileNames, err := t.envFileNames(context, service["env_file"])
	if err != nil {
		return nil, err
	}
	environment, err = t.environmentWithEnvFiles(context, envFileNames, environment)
	if err != nil {
		return nil, err
	}
	weightMounts, containerFilesMounts, err := t.mounts(context, service["volumes"], volumes)
	if err != nil {
		return nil, err
	}
	envFileMounts, err := t.envFileMounts(context, weightMounts, containerFilesMounts)
	if err != nil {
		return nil, err
	}
	exposed, err := t.exposedPorts(context, service["expose"])
	if err != nil {
		return nil, err
	}
	health, err := t.healthCheck(context, service["healthcheck"])
	if err != nil {
		return nil, err
	}
	resources, err := t.resources(context, service["deploy"])
	if err != nil {
		return nil, err
	}
	sharedMemoryBytes, err := t.sharedMemory(context, service["shm_size"])
	if err != nil {
		return nil, err
	}
	lockedMemoryLimitBytes, err := t.lockedMemoryLimit(context, service["ulimits"])
	if err != nil {
		return nil, err
	}
	liveness, err := t.liveness(context, service["x-ai-deploy"])
	if err != nil {
		return nil, err
	}
	seccompFilterPath, err := t.seccompFilterPath(context, service["security_opt"])
	if err != nil {
		return nil, err
	}
	ports := map[uint32]bool{}
	for _, port := range exposed {
		ports[port] = true
	}
	if health != nil {
		ports[health.Port] = true
	}
	var containerPorts []containerPort
	for _, port := range sortedPorts(ports) {
		// A port in no gateway upstream is reachable only by the replica's own
		// containers.
		exposure, upstream := exposures[port]
		if !upstream {
			exposure = platformv1.IngressExposure_INGRESS_EXPOSURE_NONE
		}
		containerPorts = append(containerPorts, containerPort{
			containerPort: port,
			Protocol:      platformv1.TransportProtocol_TRANSPORT_PROTOCOL_TCP.String(),
			Exposure:      exposure.String(),
		})
	}
	return &ContainerSpec{
		Name:                   name,
		ModelImageID:           modelImageID,
		Entrypoint:             entrypoint,
		Command:                command,
		Environment:            environment,
		ModelWeightMounts:      weightMounts,
		ContainerFilesMounts:   containerFilesMounts,
		EnvFileMounts:          envFileMounts,
		healthCheck:            health,
		Liveness:               liveness,
		Ports:                  containerPorts,
		Resources:              resources,
		SharedMemoryBytes:      sharedMemoryBytes,
		LockedMemoryLimitBytes: lockedMemoryLimitBytes,
		SeccompFilterPath:      seccompFilterPath,
		LogPhaseMarkers:        markers,
	}, nil
}

// environment is the service's variables. Only the mapping form is in the
// subset, and every value is a string: an unquoted `true` or `1` would
// reach the container as whatever YAML made of it.
func (t planTranslation) environment(context string, value any) (map[string]string, error) {
	variables, err := t.optionalMapping(context+" environment", value)
	if err != nil {
		return nil, err
	}
	environment := make(map[string]string, len(variables))
	for name, variable := range variables {
		text, ok := variable.(string)
		if !ok {
			return nil, t.refuse(fmt.Sprintf(
				"%s environment variable %q is %v, not a string; quote the value", context, name, variable))
		}
		environment[name] = text
	}
	return environment, nil
}

// envFileParseLinePattern is the line number compose-go's dotenv parser
// puts in an error. The rest of such an error can quote the line, which is
// secret, so the line number is all a refusal repeats.
var envFileParseLinePattern = regexp.MustCompile(`\bline (\d+)\b`)

// envFileNames is the service's env_file list, in order: each entry a bare
// filename of one of the replica's pinned env files, listed once, required.
// compose-go hands every entry over in its long form ({path, required}); a
// format or an optional file is outside the subset.
func (t planTranslation) envFileNames(context string, value any) ([]string, error) {
	context += " env_file"
	entries, err := t.optionalList(context, value)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		item, err := t.mapping(context+" entry", entry)
		if err != nil {
			return nil, err
		}
		if err := t.onlyKeys(context+" entry", item, planEnvFileKeys); err != nil {
			return nil, err
		}
		name, _ := item["path"].(string)
		if item["required"] != true {
			return nil, t.refuse(fmt.Sprintf(
				"%s marks %q as not required; every env file a plan names is one the replica pins", context, name))
		}
		if !deploymentplans.ValidEnvFileName(name) {
			return nil, t.refuse(fmt.Sprintf(
				"%s names %q, which is not an env file's filename: one filename in the plan's directory, of "+
					"1 to 128 of A-Z, a-z, 0-9, '.', '_' and '-', never '.' or '..'", context, name))
		}
		if pinned, isPinned := t.pinnedEnvFile(name); !isPinned || pinned.Mounted() {
			return nil, t.refuse(fmt.Sprintf(
				"%s names %q, which is not among the replica's pinned env files %v", context, name, t.pinnedEnvFileNames()))
		}
		if slices.Contains(names, name) {
			return nil, t.refuse(fmt.Sprintf("%s names %q twice", context, name))
		}
		names = append(names, name)
	}
	return names, nil
}

// pinnedEnvFile is the replica's pinned env file with that filename.
func (t planTranslation) pinnedEnvFile(name string) (deploymentplans.PinnedEnvFile, bool) {
	if t.spec.DeploymentPlan == nil {
		return deploymentplans.PinnedEnvFile{}, false
	}
	index := slices.IndexFunc(t.spec.DeploymentPlan.PinnedEnvFiles, func(pinned deploymentplans.PinnedEnvFile) bool {
		return pinned.EnvFileNameAsRendered == name
	})
	if index < 0 {
		return deploymentplans.PinnedEnvFile{}, false
	}
	return t.spec.DeploymentPlan.PinnedEnvFiles[index], true
}

// pinnedEnvFileNames is the filename of every pinned env file an env_file
// list may name -- every one not mounted -- in attachment order.
func (t planTranslation) pinnedEnvFileNames() []string {
	names := []string{}
	if t.spec.DeploymentPlan != nil {
		for _, pinned := range t.spec.DeploymentPlan.PinnedEnvFiles {
			if !pinned.Mounted() {
				names = append(names, pinned.EnvFileNameAsRendered)
			}
		}
	}
	return names
}

// envFileMounts is the replica's mounted env files, each read-only at its
// container path in every container, refused where it would overlap one of
// the service's own mounts: one would hide the other.
func (t planTranslation) envFileMounts(
	context string, weightMounts []ModelWeightMount, containerFilesMounts []ContainerFilesMount,
) ([]EnvFileMount, error) {
	if t.spec.DeploymentPlan == nil {
		return nil, nil
	}
	var serviceTargets []string
	for _, mount := range weightMounts {
		serviceTargets = append(serviceTargets, mount.ContainerPath)
	}
	for _, mount := range containerFilesMounts {
		serviceTargets = append(serviceTargets, mount.ContainerPath)
	}
	var mounts []EnvFileMount
	for _, pinned := range t.spec.DeploymentPlan.PinnedEnvFiles {
		if !pinned.Mounted() {
			continue
		}
		for _, target := range serviceTargets {
			if containerPathsOverlap(pinned.ContainerPath, target) {
				return nil, t.refuse(fmt.Sprintf(
					"%s mounts %q, and %s is mounted at %q; one would hide the other, so choose another "+
						"container path for the env file", context, target, pinned, pinned.ContainerPath))
			}
		}
		mounts = append(mounts, EnvFileMount{
			EnvFileNameAsRendered: pinned.EnvFileNameAsRendered,
			ContainerPath:         pinned.ContainerPath,
		})
	}
	return mounts, nil
}

// containerPathsOverlap reports whether one absolute path is the other or
// lies inside it.
func containerPathsOverlap(first, second string) bool {
	first, second = path.Clean(first), path.Clean(second)
	return first == second ||
		strings.HasPrefix(first, strings.TrimSuffix(second, "/")+"/") ||
		strings.HasPrefix(second, strings.TrimSuffix(first, "/")+"/")
}

// environmentWithEnvFiles is the container's environment the way Compose
// resolves it: the env files' variables in list order, a later file's value
// overriding an earlier one's for the same variable, and the service's own
// environment overriding them all. A `${NAME}` in an env file resolves
// against the service's environment, then the variables read so far, as
// Compose's does. A file that cannot be parsed is refused naming the file,
// its SHA-256 and the line, never the line's text.
func (t planTranslation) environmentWithEnvFiles(
	context string, envFileNames []string, serviceEnvironment map[string]string,
) (map[string]string, error) {
	if len(envFileNames) == 0 {
		return serviceEnvironment, nil
	}
	environment := make(map[string]string, len(serviceEnvironment))
	maps.Copy(environment, serviceEnvironment)
	lookup := func(variableName string) (string, bool) {
		variableValue, found := serviceEnvironment[variableName]
		return variableValue, found
	}
	for _, name := range envFileNames {
		pinned, _ := t.pinnedEnvFile(name)
		err := dotenv.ParseWithFormat(bytes.NewReader(pinned.EnvFileBytes), name, environment, lookup, dotenv.DotEnv)
		if err != nil {
			where := "a line the parser did not number"
			if match := envFileParseLinePattern.FindStringSubmatch(err.Error()); match != nil {
				where = "line " + match[1]
			}
			return nil, t.refuse(fmt.Sprintf(
				"%s names %s, which cannot be read as an env file at %s; save a corrected version of the env file "+
					"and restart the replica", context, pinned, where))
		}
	}
	maps.Copy(environment, serviceEnvironment)
	return environment, nil
}

// mounts is the service's volumes, each at its own container path: a
// declared named volume with an x-ai-deploy binding, or the plan's
// container-files directory bound read-only. Every other host path is
// refused: where things live on the node is the node's.
func (t planTranslation) mounts(
	context string,
	value any,
	volumes map[string]planVolumeBinding,
) ([]ModelWeightMount, []ContainerFilesMount, error) {
	entries, err := t.optionalList(context+" volumes", value)
	if err != nil {
		return nil, nil, err
	}
	var weightMounts []ModelWeightMount
	var containerFilesMounts []ContainerFilesMount
	seen := map[string]string{}
	for _, entry := range entries {
		mount, err := t.mapping(context+" volume", entry)
		if err != nil {
			return nil, nil, err
		}
		source, _ := mount["source"].(string)
		target, _ := mount["target"].(string)
		if err := t.onlyKeys(context+" volume", mount, append(slices.Clone(planServiceVolumeKeys), "bind")); err != nil {
			return nil, nil, err
		}
		if !strings.HasPrefix(target, "/") {
			return nil, nil, t.refuse(fmt.Sprintf("%s volume %q container path %q must be absolute", context, source, target))
		}
		if earlier, twice := seen[target]; twice {
			return nil, nil, t.refuse(fmt.Sprintf(
				"%s mounts %q twice (%q and %q); two volumes cannot share one container path",
				context, target, earlier, source))
		}
		seen[target] = source
		// The type first: compose-go reads a short-syntax host path as a
		// `bind`, and the type is the refusal that names the reason.
		switch mount["type"] {
		case "bind":
			if err := t.containerFilesBind(context, source, mount); err != nil {
				return nil, nil, err
			}
			containerFilesMounts = append(containerFilesMounts, ContainerFilesMount{ContainerPath: target})
			continue
		case "volume":
		default:
			return nil, nil, t.refuse(fmt.Sprintf(
				"%s mounts %q as a %v; only declared named volumes and %s are in the subset, and the "+
					"node decides where things live on it", context, source, mount["type"], planContainerFilesMountSource))
		}
		if mount["bind"] != nil {
			return nil, nil, t.refuse(fmt.Sprintf("%s volume %q sets bind options, which only a bind mount has", context, source))
		}
		if options, _ := mount["volume"].(map[string]any); len(options) > 0 {
			return nil, nil, t.refuse(fmt.Sprintf("%s volume %q sets volume options, which are not in the subset", context, source))
		}
		binding, bound := volumes[source]
		if !bound {
			return nil, nil, t.refuse(fmt.Sprintf(
				"%s volume %q names no declared volume with an 'x-ai-deploy' weights binding",
				context, source))
		}
		weightMounts = append(weightMounts, ModelWeightMount{
			ModelWeightDirectory: binding.modelWeightDirectory,
			ContainerPath:        target,
			ReadOnly:             mount["read_only"] == true,
		})
	}
	return weightMounts, containerFilesMounts, nil
}

// containerFilesBind refuses a bind mount that is not the one the subset
// has: the plan's ./container-files, read-only, with no other bind option.
func (t planTranslation) containerFilesBind(context, source string, mount map[string]any) error {
	if source != planContainerFilesMountSource {
		return t.refuse(fmt.Sprintf(
			"%s binds the host path %q, which is not in the subset: the node decides where things "+
				"live on it; bind a declared named volume, or put the files under the profile's %s/ "+
				"directory and mount it as '%s:<container path>:ro'",
			context, source, planContainerFilesDirectory, planContainerFilesMountSource))
	}
	if mount["read_only"] != true {
		return t.refuse(fmt.Sprintf(
			"%s mounts %s without ':ro'; the profile's container files are mounted read-only, so "+
				"write it as '%s:<container path>:ro'",
			context, planContainerFilesMountSource, planContainerFilesMountSource))
	}
	if options, _ := mount["bind"].(map[string]any); len(options) > 0 {
		if err := t.onlyKeys(fmt.Sprintf("%s volume %q bind", context, source), options, planBindMountKeys); err != nil {
			return err
		}
	}
	return nil
}

// exposedPorts is the service's expose list: plain port numbers.
func (t planTranslation) exposedPorts(context string, value any) ([]uint32, error) {
	entries, err := t.optionalList(context+" expose", value)
	if err != nil {
		return nil, err
	}
	ports := make([]uint32, 0, len(entries))
	for _, entry := range entries {
		port, ok := planPort(entry)
		if !ok {
			return nil, t.refuse(fmt.Sprintf("%s exposes %v, which is not a port number between 1 and 65535", context, entry))
		}
		ports = append(ports, port)
	}
	return ports, nil
}

// healthCheck reads the one form in the subset, a CMD that curls a URL,
// into an http probe of that URL's port and path.
func (t planTranslation) healthCheck(context string, value any) (*healthCheck, error) {
	if value == nil {
		return nil, nil
	}
	context += " healthcheck"
	check, err := t.mapping(context, value)
	if err != nil {
		return nil, err
	}
	if err := t.onlyKeys(context, check, planHealthCheckKeys); err != nil {
		return nil, err
	}
	test, err := t.strings(context+" test", check["test"])
	if err != nil {
		return nil, err
	}
	if len(test) == 0 || test[0] != "CMD" {
		return nil, t.refuse(fmt.Sprintf(
			"%s is not in the form ['CMD', 'curl', '--fail', 'http://127.0.0.1:<port>/<path>']", context))
	}
	for _, argument := range test {
		if !strings.Contains(argument, "://") {
			continue
		}
		match := planHealthURLPattern.FindStringSubmatch(argument)
		if match == nil {
			return nil, t.refuse(fmt.Sprintf(
				"%s curls %q, which is not a plain http URL with an optional port and a path", context, argument))
		}
		authority := strings.SplitN(argument, "/", 4)[2]
		port := uint32(80)
		if _, portText, hasPort := strings.Cut(authority, ":"); hasPort {
			parsed, ok := planPort(portText)
			if !ok {
				return nil, t.refuse(fmt.Sprintf("%s curls %q, whose port is not between 1 and 65535", context, argument))
			}
			port = parsed
		}
		return &healthCheck{
			Kind:               "http",
			Path:               match[2],
			Port:               port,
			IntervalSeconds:    planHealthCheckIntervalSeconds,
			TimeoutSeconds:     planHealthCheckTimeoutSeconds,
			StartPeriodSeconds: planHealthCheckStartPeriodSeconds,
			StartPeriodRetries: planHealthCheckStartPeriodRetries,
			Retries:            planHealthCheckRetries,
		}, nil
	}
	return nil, t.refuse(fmt.Sprintf(
		"%s curls no URL, so there is nothing for the inference node to probe", context))
}

// sharedMemory is the service's shm_size in bytes: zero when the service sets
// none, and then the node's own default applies. A size that is not a Compose
// memory size, or is zero, is refused here and not when the container is
// created, so the deploy fails with the reason and not at the Docker call.
func (t planTranslation) sharedMemory(context string, value any) (uint64, error) {
	if value == nil {
		return 0, nil
	}
	bytes, ok := planMemoryBytes(value)
	if !ok || bytes == 0 {
		return 0, t.refuse(fmt.Sprintf(
			"%s.shm_size is %v, not a memory size such as '8G' or '32gb' of more than 0 and at most %d bytes", context, value, uint64(planMaximumMemoryBytes)))
	}
	return bytes, nil
}

// lockedMemoryLimit is the service's ulimits.memlock in bytes: zero when the
// service sets none, and then the container engine's default applies. It is
// the one resource limit of the subset, written as one whole number: -1 for
// no limit, or a number of bytes above zero. Compose's {soft, hard} form is
// refused, because a soft limit below the hard one is a limit the engine
// inside would have to raise itself.
func (t planTranslation) lockedMemoryLimit(context string, value any) (int64, error) {
	ulimits, err := t.optionalMapping(context+" ulimits", value)
	if err != nil || ulimits == nil {
		return 0, err
	}
	if err := t.onlyKeys(context+" ulimits", ulimits, planUlimitsKeys); err != nil {
		return 0, err
	}
	if err := t.needsPermissionsFormat(context + " ulimits"); err != nil {
		return 0, err
	}
	limit, isNumber := planNumber(ulimits["memlock"])
	_, isText := ulimits["memlock"].(string)
	wholeNumber := isNumber && !isText && limit == math.Trunc(limit)
	if !wholeNumber || (limit != float64(containers.UnlimitedLockedMemory) && (limit <= 0 || limit >= planMaximumMemoryBytes)) {
		return 0, t.refuse(fmt.Sprintf(
			"%s ulimits.memlock is %v, not %d (no limit) or a whole number of bytes above 0 and below %d",
			context, ulimits["memlock"], containers.UnlimitedLockedMemory, uint64(planMaximumMemoryBytes)))
	}
	return int64(limit), nil
}

// planSeccompOptionPrefix starts the one security option a plan's compose
// file may state: a seccomp filter file among the plan's container files,
// written as Compose writes a path beside the compose file.
const planSeccompOptionPrefix = "seccomp=" + planContainerFilesMountSource + "/"

// seccompFilterPath is the file the service's security_opt names as its
// container's seccomp filter, as a path in the plan; empty when the service
// states none. security_opt is Compose's switch for all of a container's
// confinement, so one entry of one form is read and every other is refused:
// "seccomp=unconfined", an apparmor or label option, a second entry, a file
// outside the plan's container files. Whether the file is a filter a replica
// may run under is decided when the held plan is read (readSeccompFilters).
func (t planTranslation) seccompFilterPath(context string, value any) (string, error) {
	if value == nil {
		return "", nil
	}
	if err := t.needsPermissionsFormat(context + " security_opt"); err != nil {
		return "", err
	}
	options, isList := value.([]any)
	var option string
	if isList && len(options) == 1 {
		option, _ = options[0].(string)
	}
	name, isFilterFile := strings.CutPrefix(option, planSeccompOptionPrefix)
	if !isFilterFile || name == "" || path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") {
		return "", t.refuse(fmt.Sprintf(
			"%s security_opt is %v; the one security option a plan may state is a seccomp filter file among its container files, "+
				"written as one entry '%s<file>'", context, value, planSeccompOptionPrefix))
	}
	return planContainerFilesDirectory + "/" + name, nil
}

// readSeccompFilters reads the seccomp filter each container names from the
// held plan into its spec. A container runs under the file only when it is a
// filter this node admits, byte for byte (iouringseccomp): the container
// engine's default with the io_uring system calls allowed beside it. Any
// other file could open every call the default refuses, so the plan is
// refused with the file's name.
func readSeccompFilters(
	spec *ReplicaSpec, reference deploymentplans.Reference, execution *containerExecution,
	readFile func(deploymentplans.Reference, string) ([]byte, error),
) error {
	for index := range execution.Containers {
		container := &execution.Containers[index]
		if container.SeccompFilterPath == "" {
			continue
		}
		refuse := func(reason string) error {
			return invalid(spec.InferenceServiceReplicaID, fmt.Sprintf(
				"the deployment plan cannot be run: service %q names the seccomp filter ./%s, %s",
				container.Name, container.SeccompFilterPath, reason))
		}
		listed := slices.ContainsFunc(reference.Files, func(file deploymentplans.File) bool {
			return file.RelativePath == container.SeccompFilterPath
		})
		if !listed {
			return refuse("which is not among the plan's files")
		}
		content, err := readFile(reference, container.SeccompFilterPath)
		if err != nil {
			return planStoreError(spec.InferenceServiceReplicaID, reference.Digest, err)
		}
		if !iouringseccomp.IsAdmittedFilter(content) {
			return refuse("which is not a filter this inference node admits. A replica may run under the container " +
				"engine's default filter, or under that default with the io_uring system calls allowed beside it, " +
				"copied byte for byte from the deploy profile format's specification; any other filter, and a changed " +
				"copy, is refused")
		}
		container.SeccompFilter = string(content)
	}
	return nil
}

// needsPermissionsFormat refuses a field of format 8 in a plan that states an
// earlier format: a plan's format says what it may hold.
func (t planTranslation) needsPermissionsFormat(field string) error {
	if plan := t.spec.DeploymentPlan; plan != nil && plan.FormatVersion < deploymentplans.FormatVersion {
		return t.refuse(fmt.Sprintf(
			"%s is set, which deployment plan format %d adds; this plan states format %d",
			field, deploymentplans.FormatVersion, plan.FormatVersion))
	}
	return nil
}

// resources is deploy.resources: cpus and memory reservations and limits,
// and the GPU reservation, which must name exactly the replica's GPUs.
func (t planTranslation) resources(context string, value any) (*containerResources, error) {
	deploy, err := t.optionalMapping(context+" deploy", value)
	if err != nil || deploy == nil {
		return nil, err
	}
	if err := t.onlyKeys(context+" deploy", deploy, planDeployKeys); err != nil {
		return nil, err
	}
	if deploy["resources"] == nil {
		return nil, nil
	}
	context += " deploy.resources"
	resources, err := t.mapping(context, deploy["resources"])
	if err != nil {
		return nil, err
	}
	if err := t.onlyKeys(context, resources, planResourcesKeys); err != nil {
		return nil, err
	}
	reservations, err := t.optionalMapping(context+".reservations", resources["reservations"])
	if err != nil {
		return nil, err
	}
	if err := t.onlyKeys(context+".reservations", reservations, planReservationsKeys); err != nil {
		return nil, err
	}
	limits, err := t.optionalMapping(context+".limits", resources["limits"])
	if err != nil {
		return nil, err
	}
	if err := t.onlyKeys(context+".limits", limits, planLimitsKeys); err != nil {
		return nil, err
	}
	gpuUUIDs, err := t.gpuReservation(context+".reservations.devices", reservations["devices"])
	if err != nil {
		return nil, err
	}
	result := &containerResources{GPUUUIDs: gpuUUIDs}
	for _, field := range []struct {
		name        string
		value       any
		millicores  *uint32
		memoryBytes *uint64
	}{
		{name: "reservations.cpus", value: reservations["cpus"], millicores: &result.CPUReservationMillicores},
		{name: "reservations.memory", value: reservations["memory"], memoryBytes: &result.MemoryReservationBytes},
		{name: "limits.cpus", value: limits["cpus"], millicores: &result.CPULimitMillicores},
		{name: "limits.memory", value: limits["memory"], memoryBytes: &result.MemoryLimitBytes},
	} {
		if field.value == nil {
			continue
		}
		if field.millicores != nil {
			millicores, ok := planMillicores(field.value)
			if !ok {
				return nil, t.refuse(fmt.Sprintf("%s.%s is %v, not a cpu count such as '2' or 0.5", context, field.name, field.value))
			}
			*field.millicores = millicores
			continue
		}
		memoryBytes, ok := planMemoryBytes(field.value)
		if !ok {
			return nil, t.refuse(fmt.Sprintf(
				"%s.%s is %v, not a memory size such as '8G' of at most %d bytes", context, field.name, field.value, uint64(planMaximumMemoryBytes)))
		}
		*field.memoryBytes = memoryBytes
	}
	return result, nil
}

// gpuReservation checks a service's GPU device request and returns the GPU
// UUIDs it names: at most one request, for nvidia GPUs, naming by device_ids
// exactly the GPUs the replica was placed on. A plan never asks by count: the
// control plane replaced it with the operator's GPUs. A service without a
// request returns none, and its container is given no GPU.
//
// The returned list is what the container receives: the plan is the only
// source of the GPUs a container gets, never the node's own inventory
// (docs/architecture/deployment-plan-execution.md). Checking the list and
// then building the device request from elsewhere once gave every replica
// every GPU on the node.
func (t planTranslation) gpuReservation(context string, value any) ([]string, error) {
	requests, err := t.optionalList(context, value)
	if err != nil || len(requests) == 0 {
		return nil, err
	}
	if len(requests) > 1 {
		return nil, t.refuse(fmt.Sprintf("%s lists %d device requests; the subset has one", context, len(requests)))
	}
	request, err := t.mapping(context, requests[0])
	if err != nil {
		return nil, err
	}
	if err := t.onlyKeys(context, request, planDeviceRequestKeys); err != nil {
		return nil, err
	}
	if request["driver"] != "nvidia" {
		return nil, t.refuse(fmt.Sprintf("%s driver is %v; the subset reserves nvidia GPUs", context, request["driver"]))
	}
	capabilities, err := t.strings(context+" capabilities", request["capabilities"])
	if err != nil {
		return nil, err
	}
	if !slices.Equal(capabilities, []string{"gpu"}) {
		return nil, t.refuse(fmt.Sprintf("%s capabilities are %v; the subset reserves [gpu]", context, capabilities))
	}
	if _, byCount := request["count"]; byCount {
		return nil, t.refuse(fmt.Sprintf(
			"%s asks for GPUs by count; a deployment plan names the replica's GPUs by device_ids", context))
	}
	deviceIDs, err := t.strings(context+" device_ids", request["device_ids"])
	if err != nil {
		return nil, err
	}
	requested := slices.Sorted(slices.Values(deviceIDs))
	placed := slices.Sorted(slices.Values(t.spec.GPU.GPUUUIDs))
	if !slices.Equal(requested, placed) {
		return nil, t.refuse(fmt.Sprintf(
			"%s names the GPUs %v, but the replica was placed on %v", context, requested, placed))
	}
	return deviceIDs, nil
}

// liveness is the service's x-ai-deploy liveness: an optional coupling to
// another service's health.
func (t planTranslation) liveness(context string, value any) (*CrossServiceLiveness, error) {
	extension, err := t.optionalMapping(context+" x-ai-deploy", value)
	if err != nil || extension == nil {
		return nil, err
	}
	if err := t.onlyKeys(context+" x-ai-deploy", extension, planServiceExtensionKeys); err != nil {
		return nil, err
	}
	if extension["liveness"] == nil {
		return nil, nil
	}
	context += " x-ai-deploy liveness"
	coupling, err := t.mapping(context, extension["liveness"])
	if err != nil {
		return nil, err
	}
	if err := t.onlyKeys(context, coupling, planLivenessKeys); err != nil {
		return nil, err
	}
	target, _ := coupling["service"].(string)
	if !safeContainerNamePattern.MatchString(target) {
		return nil, t.refuse(fmt.Sprintf("%s names the service %v, which is not a safe container name", context, coupling["service"]))
	}
	probe, err := t.mapping(context+" httpGet", coupling["httpGet"])
	if err != nil {
		return nil, err
	}
	if err := t.onlyKeys(context+" httpGet", probe, planLivenessHTTPGetKeys); err != nil {
		return nil, err
	}
	port, ok := planPort(probe["port"])
	if !ok {
		return nil, t.refuse(fmt.Sprintf("%s httpGet port is %v, not a port number between 1 and 65535", context, probe["port"]))
	}
	path := "/"
	if probe["path"] != nil {
		path, _ = probe["path"].(string)
	}
	if !strings.HasPrefix(path, "/") {
		return nil, t.refuse(fmt.Sprintf("%s httpGet path %v must start with '/'", context, probe["path"]))
	}
	return &CrossServiceLiveness{TargetContainer: target, Path: path, Port: port}, nil
}

// checkLiveness refuses a coupling to a port its target neither exposes nor
// health-checks: it would probe nothing. The target's existence is
// checkContainers'.
func (t planTranslation) checkLiveness(containers []ContainerSpec) error {
	portsByName := map[string][]uint32{}
	for _, container := range containers {
		for _, port := range container.Ports {
			portsByName[container.Name] = append(portsByName[container.Name], port.containerPort)
		}
	}
	for _, container := range containers {
		if container.Liveness == nil {
			continue
		}
		served, exists := portsByName[container.Liveness.TargetContainer]
		if exists && !slices.Contains(served, container.Liveness.Port) {
			return t.refuse(fmt.Sprintf(
				"compose service %q liveness probes port %d, which service %q neither exposes nor "+
					"health-checks; the ports it serves are %v",
				container.Name, container.Liveness.Port, container.Liveness.TargetContainer, served))
		}
	}
	return nil
}

// refuse is the plan's refusal for this replica.
func (t planTranslation) refuse(reason string) *specInvalidError {
	return invalid(t.spec.InferenceServiceReplicaID, "the deployment plan cannot be run: "+reason)
}

// onlyKeys refuses every key outside the subset's, naming them.
func (t planTranslation) onlyKeys(context string, fields map[string]any, allowed []string) error {
	var unknown []string
	for key := range fields {
		if !slices.Contains(allowed, key) {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	slices.Sort(unknown)
	return t.refuse(fmt.Sprintf(
		"%s sets %s, which the AI Deploy Compose subset does not have; it has %s",
		context, quotedNames(unknown), quotedNames(allowed)))
}

func (t planTranslation) mapping(context string, value any) (map[string]any, error) {
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, t.refuse(fmt.Sprintf("%s is %T, not a mapping", context, value))
	}
	return fields, nil
}

func (t planTranslation) optionalMapping(context string, value any) (map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	return t.mapping(context, value)
}

func (t planTranslation) optionalList(context string, value any) ([]any, error) {
	if value == nil {
		return nil, nil
	}
	entries, ok := value.([]any)
	if !ok {
		return nil, t.refuse(fmt.Sprintf("%s is %T, not a list", context, value))
	}
	return entries, nil
}

// strings is a list of strings; the shell form of `entrypoint` and `command`
// is not in the subset, because it depends on a shell the image may not have.
func (t planTranslation) strings(context string, value any) ([]string, error) {
	entries, err := t.optionalList(context, value)
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(entries))
	for _, entry := range entries {
		text, ok := entry.(string)
		if !ok {
			return nil, t.refuse(fmt.Sprintf("%s has the entry %v, which is not a string", context, entry))
		}
		result = append(result, text)
	}
	return result, nil
}

// planPort is a port number from YAML: an integer, or a string of one.
func planPort(value any) (uint32, bool) {
	var number int64
	switch typed := value.(type) {
	case int:
		number = int64(typed)
	case int64:
		number = typed
	case uint64:
		if typed > math.MaxInt64 {
			return 0, false
		}
		number = int64(typed)
	case string:
		parsed, err := strconv.ParseInt(typed, 10, 32)
		if err != nil {
			return 0, false
		}
		number = parsed
	default:
		return 0, false
	}
	if number < 1 || number > 65535 {
		return 0, false
	}
	return uint32(number), true
}

// planNumber is a numeric YAML value, or a string of one.
func planNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case uint64:
		return float64(typed), true
	case float32:
		return float64(typed), true
	case float64:
		return typed, true
	case string:
		parsed, err := strconv.ParseFloat(strings.TrimSpace(typed), 64)
		return parsed, err == nil
	}
	return 0, false
}

// planMillicores is a compose cpu count in millicores: '0.5' or 2 is 500 or
// 2000.
func planMillicores(value any) (uint32, bool) {
	cpus, ok := planNumber(value)
	if !ok || cpus < 0 || math.IsNaN(cpus) || cpus*1000 > math.MaxUint32 {
		return 0, false
	}
	return uint32(cpus * 1000), true
}

// planMemoryBytes is a compose memory size in bytes: b, k, m, g and t are
// 1024-based, as Docker's own unit table defines them, and so are kb, mb, gb
// and tb; a bare number is bytes.
func planMemoryBytes(value any) (uint64, bool) {
	text, isText := value.(string)
	if !isText {
		number, ok := planNumber(value)
		if !ok || number < 0 || number > planMaximumMemoryBytes {
			return 0, false
		}
		return uint64(number), true
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, false
	}
	// Docker writes the units with and without the trailing b: 32g and 32gb.
	if len(text) >= 3 && strings.ContainsRune("kmgtKMGT", rune(text[len(text)-2])) && (text[len(text)-1] == 'b' || text[len(text)-1] == 'B') {
		text = text[:len(text)-1]
	}
	multipliers := map[byte]float64{'b': 1, 'k': 1 << 10, 'm': 1 << 20, 'g': 1 << 30, 't': 1 << 40}
	multiplier, hasSuffix := multipliers[strings.ToLower(text[len(text)-1:])[0]]
	if hasSuffix {
		text = text[:len(text)-1]
	} else {
		multiplier = 1
	}
	number, err := strconv.ParseFloat(text, 64)
	if err != nil || number < 0 || math.IsNaN(number) {
		return 0, false
	}
	size := number * multiplier
	if size > planMaximumMemoryBytes {
		return 0, false
	}
	return uint64(size), true
}

// quotedNames renders names as a comma-separated list of quoted strings.
func quotedNames(names []string) string {
	quoted := make([]string, 0, len(names))
	for _, name := range names {
		quoted = append(quoted, strconv.Quote(name))
	}
	return strings.Join(quoted, ", ")
}

// resolveDeploymentPlan reads a held plan into a copy of the spec: its
// containers, the plan's container-files directory, and the pinned references
// narrowed to its images. A plan not held yet returns what it waits for and
// no spec. desiredImages is every image the revision desires.
func (r *ReplicaReconciler) resolveDeploymentPlan(
	ctx context.Context,
	spec *ReplicaSpec,
	desiredImages map[string]string,
	desiredStateRevision uint64,
) (*ReplicaSpec, map[string]string, string, error) {
	replicaID := spec.InferenceServiceReplicaID
	reference := *spec.DeploymentPlan
	r.mu.Lock()
	store := r.deploymentPlans
	r.mu.Unlock()
	if store == nil {
		return nil, nil, "", &replicaReconciliationError{
			Code: reconcilerErrorCode,
			Message: fmt.Sprintf("Inference service replica %q runs deployment plan %s, but this inference "+
				"node's software was started without its deployment plan store. This is a defect in the "+
				"node's software, not a configuration problem; an error report has been generated, so "+
				"contact support with the error report id", replicaID, reference.Digest),
			Context: map[string]string{"inference_service_replica_id": replicaID, "deployment_plan_digest": reference.Digest},
		}
	}
	if err := store.WriteEnvFiles(replicaID, reference.PinnedEnvFiles); err != nil {
		return nil, nil, "", envFilesError(replicaID, err)
	}
	readiness, err := store.Promote(reference)
	if err != nil {
		return nil, nil, "", planStoreError(replicaID, reference.Digest, err)
	}
	if !readiness.Held {
		return nil, nil, readiness.Waiting, nil
	}
	composeFile, err := store.ReadFile(reference, planComposePath)
	if err != nil {
		return nil, nil, "", planStoreError(replicaID, reference.Digest, err)
	}
	var markerFile []byte
	if slices.ContainsFunc(reference.Files, func(file deploymentplans.File) bool { return file.RelativePath == planMarkerPath }) {
		markerFile, err = store.ReadFile(reference, planMarkerPath)
		if err != nil {
			return nil, nil, "", planStoreError(replicaID, reference.Digest, err)
		}
	}
	execution, err := containersFromDeploymentPlan(ctx, spec, composeFile, markerFile)
	if err != nil {
		return nil, nil, "", err
	}
	if err := readSeccompFilters(spec, reference, execution, store.ReadFile); err != nil {
		return nil, nil, "", err
	}
	resolved := *spec
	resolved.Containers = execution
	resolved.ContainerFilesDirectory = filepath.Join(store.PlanDirectory(reference.Digest), planContainerFilesDirectory)
	resolved.EnvFilesDirectory = store.EnvFilesDirectory(replicaID)
	pinned, err := pinnedFor(&resolved, desiredImages, desiredStateRevision)
	if err != nil {
		return nil, nil, "", err
	}
	return &resolved, pinned, "", nil
}

// awaitDeploymentPlan waits, inside DEPENDENCIES_LOADING, until the plan's
// files are here and verified, reporting what it waits for at every poll,
// then reads it. The file transfers fetch the files; this only watches the
// store.
func (r *ReplicaReconciler) awaitDeploymentPlan(
	ctx context.Context,
	spec *ReplicaSpec,
	desiredImages map[string]string,
	desiredStateRevision uint64,
	reportStatus func(string),
	checkTimeLimit func() error,
) (*ReplicaSpec, map[string]string, error) {
	for {
		if err := checkTimeLimit(); err != nil {
			return nil, nil, err
		}
		resolved, pinned, waiting, err := r.resolveDeploymentPlan(ctx, spec, desiredImages, desiredStateRevision)
		if err != nil {
			return nil, nil, err
		}
		if waiting == "" {
			return resolved, pinned, nil
		}
		reportStatus("Receiving the deployment plan: " + waiting)
		if err := r.clock().Sleep(ctx, secondsDuration(r.transitionPollInterval())); err != nil {
			return nil, nil, err
		}
	}
}

// envFilesError is a failure delivering the replica's pinned env files,
// classified: a deleted version is the operator's to replace, bytes that do
// not match their recorded SHA-256 are a defect that needs an error report
// (envFileSHA256MismatchOf finds it), and anything else is this node's data
// directory. No message carries a byte of an env file; each names the file,
// its version and its SHA-256.
func envFilesError(replicaID string, err error) *replicaReconciliationError {
	failureContext := map[string]string{"inference_service_replica_id": replicaID}
	var deleted *deploymentplans.EnvFileVersionDeletedError
	if errors.As(err, &deleted) {
		failureContext["env_file_id"] = deleted.EnvFileID
		failureContext["env_file_version_number"] = strconv.FormatUint(deleted.EnvFileVersionNumber, 10)
		failureContext["env_file_sha256"] = deleted.EnvFileSHA256
		return &replicaReconciliationError{
			Code: envFileVersionDeletedCode,
			Message: fmt.Sprintf("Inference service replica %q cannot start: %v, so its values are gone. "+
				"Save a new version of the env file under Env files, then restart the replica so it runs "+
				"with the new version", replicaID, deleted),
			Context: failureContext,
		}
	}
	var mismatch *deploymentplans.EnvFileSHA256MismatchError
	if errors.As(err, &mismatch) {
		failureContext["env_file_id"] = mismatch.EnvFileID
		failureContext["env_file_version_number"] = strconv.FormatUint(mismatch.EnvFileVersionNumber, 10)
		failureContext["env_file_sha256"] = mismatch.ExpectedSHA256
		failureContext["received_env_file_sha256"] = mismatch.ReceivedSHA256
		return &replicaReconciliationError{
			Code: reconcilerErrorCode,
			Message: fmt.Sprintf("Inference service replica %q cannot start: %v. This is a defect in the "+
				"platform, not a configuration problem; an error report has been generated, so contact "+
				"support with the error report id", replicaID, mismatch),
			Context: failureContext,
		}
	}
	return &replicaReconciliationError{
		Code: envFilesUnwritableCode,
		Message: fmt.Sprintf("Inference service replica %q could not write its env files to the inference "+
			"node's data directory: %v. Check that the data directory is writable and has free space; "+
			"the replica is tried again with the next deploy", replicaID, err),
		Context: failureContext,
	}
}

// planStoreError is a failure reading a plan from this node's data
// directory: a full or damaged disk the operator can act on, so it carries
// the complete reason and the next step.
func planStoreError(replicaID, digest string, err error) *replicaReconciliationError {
	return &replicaReconciliationError{
		Code: deploymentPlanUnreadableCode,
		Message: fmt.Sprintf("Inference service replica %q could not read its deployment plan %s from the "+
			"inference node's data directory: %v. Check that the data directory is readable and has free "+
			"space; the next deploy fetches the plan again", replicaID, digest, err),
		Context: map[string]string{"inference_service_replica_id": replicaID, "deployment_plan_digest": digest},
	}
}
