// The model-weight download composition: what the node's download queue is
// built from and where the node's start binds it. The queue opens lazily —
// on the first desired state whose model storage signing policy is
// complete — and reopens when a later revision changes the policy; nothing
// here implements download behavior, it composes the landed engine (the
// durable queue, the manager, the transfer) with the provider client (the
// opaimodels package). A failure to compose names the seam it could not
// build.

package main

import (
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/google/uuid"

	sigstoreroot "github.com/sigstore/sigstore-go/pkg/root"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/audit"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/downloadqueue"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelstorage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/huggingface"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/opaimodels"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
)

// downloadStackOptions overrides the pieces of the download stack the
// composition root has no production reason to change; every field is nil
// in production and set only by tests.
type downloadStackOptions struct {
	// trustedMaterial verifies Sigstore bundles in place of the OnPrem AI
	// trusted root (tests inject their own certificate authority); nil
	// verifies against the OnPrem AI trusted root the release carries.
	trustedMaterial sigstoreroot.TrustedMaterial
	// tuneManager adjusts the manager configuration before the manager is
	// built (tests shrink the chunk size for speed); nil keeps the
	// manager's defaults.
	tuneManager func(modelweights.ManagerConfig) modelweights.ManagerConfig
	// httpClient overrides the HTTP client used for direct metadata reads
	// and ranged chunk downloads (tests point it at their own origin);
	// nil builds the production client.
	httpClient *http.Client
	// huggingFaceEndpoint is the Hugging Face hub the Hugging Face source
	// reads (tests point it at their own server); empty is the public hub.
	huggingFaceEndpoint string
}

// openModelWeightsDownloadQueue builds the model-weight download queue for
// one complete model storage signing policy, in build order: the provider
// client over the node's model-storage channel with the policy's
// verification flags, the durable queue database at
// <model-weights root>/.downloads.sqlite (the root the Location names as the
// queue opens; the transfer reads the Location for every swap), the manager over both with the
// manager's defaults and the settings' worker count, and the four seams
// between them. The audit recorder rides onto the manager, so the download
// job transitions the manager itself decides are recorded in the node's
// audit ledger. The returned queue is built but not started — the
// reconciler starts it — and owns everything it was built from: its Close
// stops the workers, releases the provider client, and closes the
// database.
//
// huggingFaceAccessToken answers the Hugging Face access token of the
// desired state in force (the reconciler's HuggingFaceAccessToken): the
// Hugging Face source calls it at every request to the hub, so the queue
// holds no copy and a changed token needs no reopening.
func openModelWeightsDownloadQueue(
	location *modelweights.Location,
	huggingFaceAccessToken func() string,
	channel *modelstorage.Channel,
	settings config.Settings,
	policy modelweights.StoragePolicy,
	logger *slog.Logger,
	options downloadStackOptions,
	auditRecorder *audit.Recorder,
) (modelweights.DownloadQueue, error) {
	// The direct HTTP timeout: 60s per signed-URL call (metadata reads and
	// ranged chunks) — the model-storage HTTP timeout setting, the second
	// of the two timeout values, distinct from the channel's 30s REQUEST
	// timeout.
	httpTimeout := settings.ModelStorageHTTPTimeoutSeconds
	if httpTimeout <= 0 {
		httpTimeout = 60
	}
	httpClient := options.httpClient
	if httpClient == nil {
		httpClient = opaimodels.NewHTTPClient(secondsToDuration(httpTimeout), settings.OutboundProxy)
	}

	// The provider client: the node holds no license key — the control
	// plane asks the license server for listings and signed URLs on the
	// node's behalf over the management stream, with its license key when
	// one is stored — so the channel is the client's whole authentication.
	client, err := opaimodels.NewClient(channel, opaimodels.Options{
		HTTPClient:       httpClient,
		HTTPTimeout:      secondsToDuration(httpTimeout),
		VerifyChecksums:  true,
		VerifySignatures: policy.VerifySignatures,
		SigstoreIdentity: pointerValue(policy.SigstoreIdentity),
		SigstoreIssuer:   pointerValue(policy.SigstoreIssuer),
		TrustedMaterial:  options.trustedMaterial,
	})
	if err != nil {
		return nil, fmt.Errorf("could not build the model-storage provider client: %w", err)
	}

	modelWeightsRoot := location.Root()
	store, err := downloadqueue.Open(modelWeightsRoot + "/" + modelweights.QueueDatabaseName)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("could not open the model weight download queue: %w", err)
	}
	adapter := modelweights.NewStoreAdapter(store)

	managerConfig := modelweights.DefaultManagerConfig()
	managerConfig.MaxConcurrentDownloads = settings.ModelWeightsMaxConcurrentDownloads
	if options.tuneManager != nil {
		managerConfig = options.tuneManager(managerConfig)
	}
	// The Hugging Face source reads the hub directly, over the same HTTP
	// client: it never follows redirects (a resolve answer's location is
	// the download URL) and goes through the node's outbound proxy. It
	// sends the access token of the desired state in force to the hub, and
	// to no other host, so a gated or private repository downloads too.
	huggingFaceEndpoint := options.huggingFaceEndpoint
	if huggingFaceEndpoint == "" {
		huggingFaceEndpoint = huggingface.DefaultEndpoint
	}
	huggingFaceClient, err := huggingface.NewClient(huggingFaceEndpoint, httpClient, logger, huggingFaceAccessToken)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("could not build the Hugging Face source: %w", err)
	}

	transfer, err := modelweights.NewJobTransfer(modelweights.JobTransferConfig{
		ChunkSize: managerConfig.ChunkSize, RangeWorkers: managerConfig.RangeWorkers, RequestRetries: managerConfig.RequestRetries,
	}, modelweights.JobTransferDependencies{
		Store: adapter, HTTPClient: httpClient,
		FetchSnapshot: client.FetchSnapshot, FetchAccess: client.FetchAccess,
		ReadSmall: client.ReadSmall, VerifySignature: client.VerifySigstoreBundle,
		VerifyChecksums: true, VerifySignatures: policy.VerifySignatures,
		SigstoreIdentity: pointerValue(policy.SigstoreIdentity), SigstoreIssuer: pointerValue(policy.SigstoreIssuer),
		HuggingFace: huggingFaceClient,
		Location:    location,
	})
	if err != nil {
		client.Close()
		return nil, errors.Join(fmt.Errorf("configuring the model weight transfer: %w", err), store.Close())
	}
	manager, err := modelweights.NewManager(managerConfig, modelweights.ManagerDependencies{
		Store: adapter, ExecuteJob: transfer.Execute, AuditRecorder: auditRecorder,
		Logger: logger, WorkerID: uuid.NewString(), Jitter: rand.Float64,
	})
	if err != nil {
		client.Close()
		return nil, errors.Join(fmt.Errorf("configuring the download manager: %w", err), store.Close())
	}

	return modelweights.NewQueue(modelWeightsRoot, store, manager, client.Close), nil
}

// installModelWeightsDownloadQueue binds the lazy queue factory onto the
// reconciler — the composition root's one wiring point for the download
// machinery. The queue opens on the first complete policy and reopens on a
// change; in-flight downloads are durable and resume. The audit recorder
// reaches the manager through the factory, so the manager's download job
// transitions are recorded whenever the queue is (re)built.
//
// The queue opens under the reconciler's cached file set directory as it is at
// the moment of opening, so a queue reopened after a directory change keeps
// its records in the new directory.
func installModelWeightsDownloadQueue(
	reconciler *modelweights.Reconciler,
	channel *modelstorage.Channel,
	settings config.Settings,
	logger *slog.Logger,
	options downloadStackOptions,
	auditRecorder *audit.Recorder,
) {
	location := reconciler.Location()
	reconciler.SetQueueFactory(func(policy modelweights.StoragePolicy) (modelweights.DownloadQueue, error) {
		return openModelWeightsDownloadQueue(location, reconciler.HuggingFaceAccessToken, channel, settings, policy, logger, options, auditRecorder)
	})
}

func pointerValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func secondsToDuration(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second))
}

// modelWeightDirectoryUses is the replica reconciler's answer in the model
// weights' own shape: which running replica resolved which model weight
// directory, and when.
func modelWeightDirectoryUses(uses []reconciliation.ModelWeightDirectoryUse) []modelweights.DirectoryUse {
	result := make([]modelweights.DirectoryUse, 0, len(uses))
	for _, use := range uses {
		result = append(result, modelweights.DirectoryUse{
			ModelWeightDirectory: use.ModelWeightDirectory,
			StartedAt:            use.ResolvedAt,
			DirectProcess:        use.DirectProcess,
		})
	}
	return result
}
