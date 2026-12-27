// The steps a command that runs as root hands to the inference node's
// service account: every write into a tree the service account owns (the
// join's identity files and database, the database rows the membership
// commands change, the audit rows of an update, downloading into the update
// cache, unpacking a release, the version switch and its rollback). The
// root command runs each one through installer.(*Installer).AsServiceAccount,
// which re-executes this binary as `onprem-ai-node internal-step <step>` under the
// service account's uid and gid, so every file is created with the right
// owner and nothing is ever handed over afterwards
// (docs/architecture/inference-node-file-layout.md, L1 and L2).
//
// A step reads its input as JSON on stdin (a join token never appears on a
// command line), prints its progress on stdout, and answers its result or
// its classified failure; installer.StepFailure carries the classification
// back, so an expected failure stays expected and a defect still generates
// its error report in the root command.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/installer"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

// The step names: stable within one binary, never typed by an operator.
const (
	stepJoin                         = "join"
	stepRecordInferenceNodeID        = "record-inference-node-id"
	stepReplaceControlPlaneAddresses = "replace-control-plane-addresses"
	stepInstallRelease               = "install-release"
	stepSwitchRelease                = "switch-release"
	stepRollbackRelease              = "rollback-release"
	stepReadNodeDatabase             = "read-node-database"
)

// nodeDatabaseFacts are what the root commands read from the node's
// database: the facts the uninstall and the membership commands act on, and
// the release the control plane pins. The database is the service
// account's, and opening it writes (SQLite's journal files), so even a read
// runs as the service account; root then validates every value before
// acting on it (root_safety.go).
type nodeDatabaseFacts struct {
	Present                bool                  `json:"present"`
	InferenceNodeID        string                `json:"inference_node_id"`
	ControlPlaneAddresses  []string              `json:"control_plane_addresses"`
	CachedFileSetDirectory string                `json:"cached_file_set_directory"`
	ModelWeights           []recordedModelWeight `json:"model_weights"`
	ModelImages            []recordedModelImage  `json:"model_images"`
	Engines                []recordedEngineRow   `json:"engines"`
	PinnedRelease          string                `json:"pinned_release"`
}

type recordedModelWeight struct {
	Provider             string `json:"provider"`
	ModelWeightsCacheKey string `json:"model_weights_cache_key"`
}

type recordedModelImage struct {
	ImageReference string `json:"image_reference"`
	ExpectedDigest string `json:"expected_digest"`
}

type recordedEngineRow struct {
	InferenceServiceReplicaID string `json:"inference_service_replica_id"`
	PID                       int    `json:"pid"`
	StartTicks                int64  `json:"start_ticks"`
}

type nodeDatabaseStepInput struct {
	DatabasePath string `json:"database_path"`
}

// readNodeDatabase reads the facts without creating anything: no database
// answers Present false. A fact that cannot be read stays absent, the way
// the inventory always treated it.
func readNodeDatabase(ctx context.Context, databasePath string) (nodeDatabaseFacts, error) {
	var facts nodeDatabaseFacts
	if err := refuseUnsafeDatabase(databasePath); err != nil {
		return facts, err
	}
	if !errorReportDatabaseExists(databasePath) {
		return facts, nil
	}
	facts.Present = true
	store, err := state.Open(databasePath)
	if err != nil {
		return facts, err
	}
	defer func() { _ = store.Close() }()
	if id, err := store.LoadInferenceNodeID(ctx); err == nil {
		facts.InferenceNodeID = id
	}
	if candidates, err := store.ControlPlaneConnectionCandidates(ctx); err == nil {
		for _, endpoint := range append(candidates.Announced, candidates.Recovery...) {
			facts.ControlPlaneAddresses = append(facts.ControlPlaneAddresses, endpoint.ControlPlaneAddress)
		}
	}
	if directory, err := store.CachedFileSetDirectory(ctx); err == nil {
		facts.CachedFileSetDirectory = directory
	}
	if directories, err := store.ListModelWeightDirectories(ctx); err == nil {
		for _, directory := range directories {
			facts.ModelWeights = append(facts.ModelWeights, recordedModelWeight{Provider: directory.Provider, ModelWeightsCacheKey: directory.ModelWeightsCacheKey})
		}
	}
	if images, err := store.ListModelImages(ctx); err == nil {
		for _, image := range images {
			facts.ModelImages = append(facts.ModelImages, recordedModelImage{ImageReference: image.ImageReference, ExpectedDigest: image.ExpectedDigest})
		}
	}
	if replicas, err := store.ListInferenceServiceReplicas(ctx); err == nil {
		for _, replica := range replicas {
			if replica.EnginePID != 0 {
				facts.Engines = append(facts.Engines, recordedEngineRow{
					InferenceServiceReplicaID: replica.InferenceServiceReplicaID, PID: replica.EnginePID, StartTicks: replica.EngineStartTicks})
			}
		}
	}
	if desiredState, err := store.LoadDesiredState(ctx); err == nil && desiredState != nil {
		facts.PinnedRelease = desiredState.GetLifecycleManagerRelease().GetVersion()
	}
	return facts, nil
}

// readNodeDatabaseAs reads the facts as the service account.
func readNodeDatabaseAs(ctx context.Context, install *installer.Installer, databasePath string, stdout, stderr io.Writer) (nodeDatabaseFacts, error) {
	var facts nodeDatabaseFacts
	err := runServiceAccountStep(ctx, install, stepReadNodeDatabase, nodeDatabaseStepInput{DatabasePath: databasePath}, &facts, stdout, stderr)
	return facts, err
}

// joinStepInput is one join, the credentials included: it reaches the step
// on stdin only.
type joinStepInput struct {
	ControlPlaneAddress   string `json:"control_plane_address"`
	JoinToken             string `json:"join_token"`
	PinnedRootFingerprint string `json:"pinned_root_fingerprint"`
	DataDirectory         string `json:"data_directory"`
	DatabasePath          string `json:"database_path"`
	AsNewNode             bool   `json:"as_new_node"`
	// OutboundProxy is the forward proxy the join dials through.
	OutboundProxy proxyStepInput `json:"outbound_proxy"`
}

type joinStepResult struct {
	InferenceNodeID string `json:"inference_node_id"`
}

type inferenceNodeIDStepInput struct {
	DatabasePath    string `json:"database_path"`
	InferenceNodeID string `json:"inference_node_id"`
}

// controlPlaneAddressesStepInput are the control-plane addresses that become the
// database's endpoints. With KeepKnown, the ones it connected through before stay.
type controlPlaneAddressesStepInput struct {
	DatabasePath string   `json:"database_path"`
	Addresses    []string `json:"addresses"`
	KeepKnown    bool     `json:"keep_known"`
}

// releaseStepInput names an executor and, for an install, the release pin.
type releaseStepInput struct {
	SoftwareReleaseURL string         `json:"distribution_base_url"`
	InstallRoot        string         `json:"install_root"`
	CacheDirectory     string         `json:"cache_directory"`
	Target             string         `json:"target"`
	Release            string         `json:"release"`
	ManifestSHA256     string         `json:"manifest_sha256"`
	OutboundProxy      proxyStepInput `json:"outbound_proxy"`
}

// proxyStepInput is the forward proxy of the command that starts a step: the
// step dials the way the command does.
type proxyStepInput struct {
	HTTPSProxy string               `json:"https_proxy"`
	NoProxy    string               `json:"no_proxy"`
	Source     outboundproxy.Source `json:"source"`
}

func proxyStepInputOf(proxy *outboundproxy.Proxy) proxyStepInput {
	return proxyStepInput{HTTPSProxy: proxy.HTTPSProxySetting(), NoProxy: proxy.NoProxy(), Source: proxy.Source()}
}

func (input proxyStepInput) proxy() (*outboundproxy.Proxy, error) {
	return config.NewOutboundProxy(input.Source, input.HTTPSProxy, input.NoProxy)
}

type rollbackStepResult struct {
	Previous string `json:"previous"`
}

// serviceAccountSteps are every step this binary runs as the service account.
var serviceAccountSteps = map[string]installer.StepHandler{
	stepJoin: func(ctx context.Context, raw []byte, stdout io.Writer) (any, error) {
		var input joinStepInput
		if err := decodeStepInput(stepJoin, raw, &input); err != nil {
			return nil, err
		}
		proxy, err := input.OutboundProxy.proxy()
		if err != nil {
			return nil, err
		}
		inferenceNodeID, err := joinControlPlane(ctx, joinRequest{
			outboundProxy:       proxy,
			controlPlaneAddress: input.ControlPlaneAddress,
			credentials:         joinCredentials{joinToken: input.JoinToken, pinnedRootFingerprint: input.PinnedRootFingerprint},
			dataDirectory:       input.DataDirectory,
			databasePath:        input.DatabasePath,
			asNewNode:           input.AsNewNode,
			stdout:              stdout,
		})
		return joinStepResult{InferenceNodeID: inferenceNodeID}, err
	},
	stepRecordInferenceNodeID: func(ctx context.Context, raw []byte, _ io.Writer) (any, error) {
		var input inferenceNodeIDStepInput
		if err := decodeStepInput(stepRecordInferenceNodeID, raw, &input); err != nil {
			return nil, err
		}
		return struct{}{}, persistInferenceNodeID(ctx, input.DatabasePath, input.InferenceNodeID)
	},
	stepReplaceControlPlaneAddresses: func(ctx context.Context, raw []byte, _ io.Writer) (any, error) {
		var input controlPlaneAddressesStepInput
		if err := decodeStepInput(stepReplaceControlPlaneAddresses, raw, &input); err != nil {
			return nil, err
		}
		return struct{}{}, replaceControlPlaneAddresses(ctx, input.DatabasePath, input.Addresses, input.KeepKnown)
	},
	stepInstallRelease: func(ctx context.Context, raw []byte, stdout io.Writer) (any, error) {
		var input releaseStepInput
		if err := decodeStepInput(stepInstallRelease, raw, &input); err != nil {
			return nil, err
		}
		release, err := version.ParseReleaseVersion(input.Release)
		if err != nil {
			return nil, err
		}
		executor, err := input.executor(stdout)
		if err != nil {
			return nil, err
		}
		manifest, err := executor.FetchManifest(ctx, updater.Pin{Version: release, ManifestSHA256: input.ManifestSHA256})
		if err != nil {
			return nil, err
		}
		return struct{}{}, executor.Install(ctx, manifest)
	},
	stepSwitchRelease: func(_ context.Context, raw []byte, stdout io.Writer) (any, error) {
		var input releaseStepInput
		if err := decodeStepInput(stepSwitchRelease, raw, &input); err != nil {
			return nil, err
		}
		release, err := version.ParseReleaseVersion(input.Release)
		if err != nil {
			return nil, err
		}
		executor, err := input.executor(stdout)
		if err != nil {
			return nil, err
		}
		return struct{}{}, executor.Switch(release)
	},
	stepRollbackRelease: func(_ context.Context, raw []byte, stdout io.Writer) (any, error) {
		var input releaseStepInput
		if err := decodeStepInput(stepRollbackRelease, raw, &input); err != nil {
			return nil, err
		}
		executor, err := input.executor(stdout)
		if err != nil {
			return nil, err
		}
		previous, err := executor.Rollback()
		return rollbackStepResult{Previous: previous.Exact()}, err
	},
	stepReadNodeDatabase: func(ctx context.Context, raw []byte, _ io.Writer) (any, error) {
		var input nodeDatabaseStepInput
		if err := decodeStepInput(stepReadNodeDatabase, raw, &input); err != nil {
			return nil, err
		}
		return readNodeDatabase(ctx, input.DatabasePath)
	},
}

func (input releaseStepInput) executor(stdout io.Writer) (*updater.Executor, error) {
	proxy, err := input.OutboundProxy.proxy()
	if err != nil {
		return nil, err
	}
	return &updater.Executor{
		OutboundProxy:      proxy,
		SoftwareReleaseURL: input.SoftwareReleaseURL,
		InstallRoot:        input.InstallRoot,
		CacheDirectory:     input.CacheDirectory,
		Target:             input.Target,
		Progress:           func(stage, detail string) { _, _ = fmt.Fprintf(stdout, "==> %s: %s\n", stage, detail) },
	}, nil
}

func decodeStepInput(step string, raw []byte, into any) error {
	if err := json.Unmarshal(raw, into); err != nil {
		return fmt.Errorf("the %s step could not read its input (%w)", step, err)
	}
	return nil
}

// classifyStepFailure carries a step's failure across the process boundary
// with its type: an installer failure, an updater failure, or an
// unclassified error, each with its complete message.
func classifyStepFailure(err error) *installer.StepFailure {
	var installFailure *installer.Failure
	if errors.As(err, &installFailure) {
		return &installer.StepFailure{Kind: installer.StepFailureKindInstaller, Code: installFailure.Code,
			Message: installFailure.Message, Expected: installFailure.Expected}
	}
	var updateFailure *updater.Failure
	if errors.As(err, &updateFailure) {
		return &installer.StepFailure{Kind: installer.StepFailureKindUpdater, Code: updateFailure.Code,
			Message: updateFailure.Message, Expected: updateFailure.Retryable}
	}
	return &installer.StepFailure{Kind: installer.StepFailureKindError, Message: err.Error()}
}

// fromStepFailure rebuilds the failure type a step returned, so the root
// command classifies it the way it classifies its own failures.
func fromStepFailure(err error) error {
	var failure *installer.StepFailure
	if !errors.As(err, &failure) {
		return err
	}
	switch failure.Kind {
	case installer.StepFailureKindInstaller:
		return &installer.Failure{Code: failure.Code, Message: failure.Message, Expected: failure.Expected}
	case installer.StepFailureKindUpdater:
		return &updater.Failure{Code: failure.Code, Message: failure.Message, Retryable: failure.Expected}
	default:
		return errors.New(failure.Message)
	}
}

// runServiceAccountStep runs one step as the service account and returns
// its failure in the type the step returned.
func runServiceAccountStep(ctx context.Context, install *installer.Installer, step string, input, output any, stdout, stderr io.Writer) error {
	return fromStepFailure(install.AsServiceAccount(ctx, step, input, output, stdout, stderr))
}

// runInternalStep is the child side of a step: `onprem-ai-node internal-step <step>`.
func runInternalStep(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "Error: an internal step runs only when this program starts it for itself.")
		return 2
	}
	// A step finishes when the terminal it writes to is gone, like the command that
	// started it (outliveTheTerminal).
	signal.Ignore(syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return installer.RunStepChild(ctx, args[0], serviceAccountSteps, classifyStepFailure)
}
