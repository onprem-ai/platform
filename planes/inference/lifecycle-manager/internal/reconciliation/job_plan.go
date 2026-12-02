// A one-off job's deployment plan: a compose file that runs once, next to a
// replica. It is read with the same loader and the same subset rules as a
// replica's plan (deployment_plan.go), and translated with the same container
// translation; a job's plan differs in what it declares:
//
//   - exactly one service, and no gateway upstream, health check or marker:
//     a job is not served and not kept running, it runs to its end;
//   - the service joins the replica's network, declared at the top level as
//     an external network named for the replica, so it reaches the replica's
//     containers by their names;
//   - no GPU or published port: the subset refuses them in a job;
//   - format 7 adds read-only volumes, each a declared volume whose
//     x-ai-deploy names one cached file set (`cached_file_set_path`,
//     `<provider>/<cache_key>`) the job's start lists in cached_file_set_mounts;
//     the node binds the set's directory in its cache there, read-only, and no
//     other host path.

package reconciliation

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
)

// The keys a job plan may carry beyond a replica plan's: the top-level
// networks, and a service's networks list.
var (
	jobPlanTopLevelKeys = []string{"name", "services", "networks"}
	jobPlanServiceKeys  = []string{"image", "entrypoint", "command", "environment", "env_file", "networks"}
	// Format 7 adds the top-level volumes and a service's volumes.
	jobPlanMountsTopLevelKeys  = []string{"name", "services", "networks", "volumes"}
	jobPlanMountsServiceKeys   = []string{"image", "entrypoint", "command", "environment", "env_file", "networks", "volumes"}
	jobPlanVolumeExtensionKeys = []string{"cached_file_set_path"}
	jobPlanNetworkKeys         = []string{"external", "name"}
	jobPlanServiceNetworkKey   = []string{"aliases", "ipv4_address", "ipv6_address", "link_local_ips", "priority", "mac_address", "driver_opts", "gw_priority", "interface_name"}
)

// JobPlanContainer is a job plan's one service, translated.
type JobPlanContainer struct {
	ServiceName  string
	ModelImageID string
	// Image is the plan's image reference, by digest.
	Image       string
	Entrypoint  []string
	Command     []string
	Environment map[string]string
	// Mounts are the cached file sets the service reads, each read-only at
	// its container path (format 7).
	Mounts []JobCachedFileSetMount
}

// JobCachedFileSetMount is one cached file set a job reads: the set
// (`<provider>/<cache_key>`) and where the container sees it, always
// read-only.
type JobCachedFileSetMount struct {
	CachedFileSetPath string
	ContainerPath     string
}

// JobPlanFromHeld reads a job's held plan into its one container. A plan not
// held yet answers what it waits for and no container. Every refusal is a
// *specInvalidError naming the field.
//
// listedMounts are the cached file sets the job's start lists: a volume may
// name only one of them, and every listed one must be mounted.
func JobPlanFromHeld(
	ctx context.Context,
	store *deploymentplans.Store,
	inferenceServiceReplicaID string,
	reference deploymentplans.Reference,
	listedMounts []string,
) (*JobPlanContainer, string, error) {
	// A job writes nothing into the replica's env files directory, which holds
	// the replica's own mounted env files: a job's env_file values resolve
	// from the pinned bytes in its reference, and a mounted one is refused.
	if err := deploymentplans.VerifyPinnedEnvFiles(reference.PinnedEnvFiles); err != nil {
		return nil, "", envFilesError(inferenceServiceReplicaID, err)
	}
	for _, pinned := range reference.PinnedEnvFiles {
		if pinned.Mounted() {
			return nil, "", invalid(inferenceServiceReplicaID, fmt.Sprintf(
				"the job's deployment plan mounts %s; a job takes env files only through its service's env_file list",
				pinned))
		}
	}
	readiness, err := store.Promote(reference)
	if err != nil {
		return nil, "", planStoreError(inferenceServiceReplicaID, reference.Digest, err)
	}
	if !readiness.Held {
		return nil, readiness.Waiting, nil
	}
	composeFile, err := store.ReadFile(reference, planComposePath)
	if err != nil {
		return nil, "", planStoreError(inferenceServiceReplicaID, reference.Digest, err)
	}
	container, err := jobContainerFromPlan(ctx, inferenceServiceReplicaID, &reference, composeFile, listedMounts)
	return container, "", err
}

// jobContainerFromPlan translates a job plan's compose file.
func jobContainerFromPlan(
	ctx context.Context,
	inferenceServiceReplicaID string,
	reference *deploymentplans.Reference,
	composeFile []byte,
	listedMounts []string,
) (*JobPlanContainer, error) {
	translation := planTranslation{spec: &ReplicaSpec{
		InferenceServiceReplicaID: inferenceServiceReplicaID,
		DeploymentPlan:            reference,
	}}
	model, err := translation.load(ctx, composeFile)
	if err != nil {
		return nil, err
	}
	mountsAllowed := reference.FormatVersion >= deploymentplans.JobMountsFormatVersion
	topLevelKeys, serviceKeys := jobPlanTopLevelKeys, jobPlanServiceKeys
	if mountsAllowed {
		topLevelKeys, serviceKeys = jobPlanMountsTopLevelKeys, jobPlanMountsServiceKeys
	}
	if err := translation.onlyKeys("the job's compose file", model, topLevelKeys); err != nil {
		return nil, err
	}
	if !mountsAllowed && len(listedMounts) > 0 {
		return nil, translation.refuse(fmt.Sprintf(
			"the job's start lists cached file sets to mount (%s), and its plan is format %d, which mounts none; "+
				"a job plan that mounts cached file sets is format %d",
			strings.Join(listedMounts, ", "), reference.FormatVersion, deploymentplans.JobMountsFormatVersion))
	}
	volumeSets, err := translation.jobVolumeBindings(model["volumes"], listedMounts)
	if err != nil {
		return nil, err
	}
	replicaNetwork := containers.ReplicaNetworkName(inferenceServiceReplicaID)
	networkKey, err := translation.jobNetwork(model["networks"], replicaNetwork)
	if err != nil {
		return nil, err
	}
	services, err := translation.mapping("the job's compose file's services", model["services"])
	if err != nil {
		return nil, err
	}
	if len(services) != 1 {
		return nil, translation.refuse(fmt.Sprintf("a job's compose file declares exactly one service, not %d", len(services)))
	}
	var name string
	var fields map[string]any
	for serviceName, value := range services {
		name = serviceName
		fields, err = translation.mapping(fmt.Sprintf("compose service %q", serviceName), value)
		if err != nil {
			return nil, err
		}
	}
	context := fmt.Sprintf("compose service %q", name)
	if err := translation.onlyKeys(context, fields, serviceKeys); err != nil {
		return nil, err
	}
	if err := translation.jobServiceNetworks(context, fields["networks"], networkKey); err != nil {
		return nil, err
	}
	delete(fields, "networks")
	mounts, err := translation.jobMounts(context, fields["volumes"], volumeSets)
	if err != nil {
		return nil, err
	}
	delete(fields, "volumes")
	if err := checkEveryListedSetMounted(translation, listedMounts, mounts); err != nil {
		return nil, err
	}
	container, err := translation.container(name, fields, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	image, _ := fields["image"].(string)
	if !strings.Contains(image, "@sha256:") {
		return nil, translation.refuse(fmt.Sprintf(
			"%s image %q is not pinned by digest; a job's image is <repository>:<tag>@sha256:<hex>", context, image))
	}
	return &JobPlanContainer{
		ServiceName:  name,
		ModelImageID: container.ModelImageID,
		Image:        image,
		Entrypoint:   container.Entrypoint,
		Command:      container.Command,
		Environment:  container.Environment,
		Mounts:       mounts,
	}, nil
}

// jobVolumeBindings reads the job plan's declared volumes: each binds one
// cached file set the job's start lists, by its `<provider>/<cache_key>`.
func (t planTranslation) jobVolumeBindings(value any, listedMounts []string) (map[string]string, error) {
	declarations, err := t.optionalMapping("the job's compose file's volumes", value)
	if err != nil {
		return nil, err
	}
	bindings := map[string]string{}
	for name, declarationValue := range declarations {
		context := fmt.Sprintf("the job's volume %q", name)
		declaration, err := t.mapping(context, declarationValue)
		if err != nil {
			return nil, err
		}
		if err := t.onlyKeys(context, declaration, planVolumeDeclarationKeys); err != nil {
			return nil, err
		}
		extension, err := t.mapping(context+" x-ai-deploy", declaration["x-ai-deploy"])
		if err != nil {
			return nil, err
		}
		if err := t.onlyKeys(context+" x-ai-deploy", extension, jobPlanVolumeExtensionKeys); err != nil {
			return nil, err
		}
		path, _ := extension["cached_file_set_path"].(string)
		if path == "" {
			return nil, t.refuse(context + " names no cached_file_set_path; a job's volume binds one cached file set")
		}
		if !isCachedFileSetPath(path) {
			return nil, t.refuse(fmt.Sprintf(
				"%s cached_file_set_path %q must be `<provider>/<cache_key>`, two safe path components", context, path))
		}
		if !slices.Contains(listedMounts, path) {
			return nil, t.refuse(fmt.Sprintf(
				"%s binds the cached file set %q, which the job's start does not list in cached_file_set_mounts %v",
				context, path, listedMounts))
		}
		bindings[name] = path
	}
	return bindings, nil
}

// jobMounts is the service's volumes: each a declared volume, mounted
// read-only at its own absolute container path.
func (t planTranslation) jobMounts(context string, value any, volumeSets map[string]string) ([]JobCachedFileSetMount, error) {
	entries, err := t.optionalList(context+" volumes", value)
	if err != nil {
		return nil, err
	}
	var mounts []JobCachedFileSetMount
	seen := map[string]bool{}
	for _, entry := range entries {
		mount, err := t.mapping(context+" volume", entry)
		if err != nil {
			return nil, err
		}
		source, _ := mount["source"].(string)
		target, _ := mount["target"].(string)
		// The type first: compose-go reads a short-syntax host path as a
		// `bind`, and the type is the refusal that names the reason.
		if mount["type"] != "volume" {
			return nil, t.refuse(fmt.Sprintf(
				"%s mounts %q as a %v; a job mounts only its declared volumes, each a cached file set, and the node "+
					"decides where things live on it", context, source, mount["type"]))
		}
		if err := t.onlyKeys(context+" volume", mount, planServiceVolumeKeys); err != nil {
			return nil, err
		}
		if options, _ := mount["volume"].(map[string]any); len(options) > 0 {
			return nil, t.refuse(fmt.Sprintf("%s volume %q sets volume options, which are not in the subset", context, source))
		}
		if mount["read_only"] != true {
			return nil, t.refuse(fmt.Sprintf(
				"%s mounts %q without read_only: true; a job reads a cached file set and never writes it", context, source))
		}
		if !strings.HasPrefix(target, "/") {
			return nil, t.refuse(fmt.Sprintf("%s volume %q container path %q must be absolute", context, source, target))
		}
		if seen[target] {
			return nil, t.refuse(fmt.Sprintf("%s mounts two volumes at %q", context, target))
		}
		seen[target] = true
		path, bound := volumeSets[source]
		if !bound {
			return nil, t.refuse(fmt.Sprintf("%s volume %q names no declared volume bound to a cached file set", context, source))
		}
		mounts = append(mounts, JobCachedFileSetMount{CachedFileSetPath: path, ContainerPath: target})
	}
	return mounts, nil
}

// checkEveryListedSetMounted refuses a start that lists a cached file set the
// plan does not mount: the node would wait for a download nothing reads.
func checkEveryListedSetMounted(t planTranslation, listedMounts []string, mounts []JobCachedFileSetMount) error {
	for _, listed := range listedMounts {
		if !slices.ContainsFunc(mounts, func(mount JobCachedFileSetMount) bool { return mount.CachedFileSetPath == listed }) {
			return t.refuse(fmt.Sprintf(
				"the job's start lists the cached file set %q in cached_file_set_mounts, and its plan mounts it nowhere", listed))
		}
	}
	return nil
}

// jobNetwork is the one network a job plan declares: external, named for the
// replica the job runs next to. Answers the key the service names it by.
func (t planTranslation) jobNetwork(value any, replicaNetwork string) (string, error) {
	networks, err := t.mapping("the job's compose file's networks", value)
	if err != nil {
		return "", err
	}
	if len(networks) != 1 {
		return "", t.refuse(fmt.Sprintf(
			"a job's compose file declares exactly one network, the replica's (external, name %q), not %d",
			replicaNetwork, len(networks)))
	}
	for key, raw := range networks {
		context := fmt.Sprintf("the job's network %q", key)
		network, err := t.mapping(context, raw)
		if err != nil {
			return "", err
		}
		if err := t.onlyKeys(context, network, jobPlanNetworkKeys); err != nil {
			return "", err
		}
		if external, _ := network["external"].(bool); !external {
			return "", t.refuse(context + " is not external; a job joins the replica's network, it never creates one")
		}
		if name, _ := network["name"].(string); name != replicaNetwork {
			return "", t.refuse(fmt.Sprintf("%s names %q, not the replica's network %q", context, name, replicaNetwork))
		}
		return key, nil
	}
	return "", nil
}

// jobServiceNetworks checks that the service joins exactly the declared
// network, with no option of its own.
func (t planTranslation) jobServiceNetworks(context string, value any, networkKey string) error {
	attachments, err := t.mapping(context+" networks", value)
	if err != nil {
		return err
	}
	if len(attachments) != 1 {
		return t.refuse(fmt.Sprintf("%s joins %d networks; a job joins exactly the replica's network", context, len(attachments)))
	}
	options, joins := attachments[networkKey]
	if !joins {
		return t.refuse(fmt.Sprintf("%s does not join the network %q the compose file declares", context, networkKey))
	}
	if options == nil {
		return nil
	}
	settings, err := t.mapping(fmt.Sprintf("%s network %q", context, networkKey), options)
	if err != nil {
		return err
	}
	for key, setting := range settings {
		if !slices.Contains(jobPlanServiceNetworkKey, key) {
			return t.refuse(fmt.Sprintf("%s network %q sets %q, which a job's compose file does not take", context, networkKey, key))
		}
		if setting != nil && !isEmpty(setting) {
			return t.refuse(fmt.Sprintf("%s network %q sets %q; a job joins the replica's network with no option of its own", context, networkKey, key))
		}
	}
	return nil
}

// isEmpty is a value compose-go writes for an option left out.
func isEmpty(value any) bool {
	switch typed := value.(type) {
	case string:
		return typed == ""
	case []any:
		return len(typed) == 0
	case map[string]any:
		return len(typed) == 0
	case int, int64, float64:
		return typed == 0
	}
	return false
}

// isCachedFileSetPath reports whether a value is `<provider>/<cache_key>`,
// two safe path components: a name in the node's cache, never a host path.
func isCachedFileSetPath(path string) bool {
	components := strings.Split(path, "/")
	return len(components) == 2 && safeComponentPattern.MatchString(components[0]) && safeComponentPattern.MatchString(components[1])
}
