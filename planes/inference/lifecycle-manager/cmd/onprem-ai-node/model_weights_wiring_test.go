// The model-weight download composition tests: the queue factory wired the
// way main.go wires it, opened lazily by the reconciler on the first
// complete signing policy, run end to end against a fake provider — a
// model-storage channel responder answering from the fake control plane's
// model-storage origin, with the bytes on its HTTP origin — so a desired
// weight is enqueued, claimed by a worker, pulled through the provider in
// chunks, integrity-verified, promoted, and reported READY. No control
// plane is deployed, and no real provider, license key, or Sigstore service
// is touched: the trusted material is injected.
package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/managementstream/fakecontrolplane"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelstorage"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/modelweights/opaimodels/testsigning"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/state"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/testwait"
	"google.golang.org/protobuf/types/known/timestamppb"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// modelStorageTestSettings loads the node configuration over a temporary
// data directory, the way the wiring tests do.
func modelStorageTestSettings(t *testing.T) config.Settings {
	t.Helper()
	dataDirectory := t.TempDir()
	t.Setenv("INFERENCE_NODE_DATA_DIRECTORY", dataDirectory)
	t.Setenv("INFERENCE_NODE_DATABASE_PATH", filepath.Join(dataDirectory, "inference-node.sqlite"))
	t.Setenv("BOOTSTRAP_CONTROL_PLANE_ADDRESSES", "127.0.0.1:1")
	settings, err := config.Load(os.Getenv)
	if err != nil {
		t.Fatalf("loading the test configuration: %v", err)
	}
	return settings
}

// modelStorageChannelOverOrigin builds the model-storage channel the way
// the management client installs it in production, with a sender that
// answers from the fake origin — the same answers the fake control plane's
// own responder gives: listings with the payload and metadata objects, and
// complete access grants with signed-URL-like paths.
func modelStorageChannelOverOrigin(origin *fakecontrolplane.FakeModelStorage) *modelstorage.Channel {
	var channel *modelstorage.Channel
	channel = modelstorage.NewChannel(func(ctx context.Context, request *platformv1.ModelStorageRequest) error {
		switch branch := request.GetRequest().(type) {
		case *platformv1.ModelStorageRequest_ListFiles:
			dirName, prefix := branch.ListFiles.GetDirectoryName(), branch.ListFiles.GetPrefix()
			objects, _, err := origin.FileList(dirName, prefix)
			if err != nil {
				channel.Dispatch(&platformv1.ModelStorageResponse{
					RequestId: request.GetRequestId(),
					Error: &platformv1.ErrorDetail{
						Code: "model-storage-error", Message: err.Error(), Retryable: false,
					},
				})
				return nil //nolint:nilerr // the origin's failure is already delivered to the requester as the dispatched response's ErrorDetail, not swallowed
			}
			fileList := &platformv1.ModelStorageFileList{DirectoryName: dirName, Prefix: prefix}
			for _, object := range objects {
				fileList.Objects = append(fileList.Objects, &platformv1.ModelStorageFile{
					RelativePath: object["relative_path"].(string),
					SizeBytes:    uint64(object["size_bytes"].(int64)),
				})
			}
			channel.Dispatch(&platformv1.ModelStorageResponse{
				RequestId: request.GetRequestId(),
				Response:  &platformv1.ModelStorageResponse_FileList{FileList: fileList},
			})
		case *platformv1.ModelStorageRequest_Access:
			dirName, relativePath := branch.Access.GetDirectoryName(), branch.Access.GetRelativePath()
			content, err := origin.ReadFile(dirName, relativePath)
			if err != nil {
				channel.Dispatch(&platformv1.ModelStorageResponse{
					RequestId: request.GetRequestId(),
					Error: &platformv1.ErrorDetail{
						Code: "model-storage-error", Message: err.Error(), Retryable: false,
					},
				})
				return nil //nolint:nilerr // the origin's failure is already delivered to the requester as the dispatched response's ErrorDetail, not swallowed
			}
			digest := sha256.Sum256(content)
			channel.Dispatch(&platformv1.ModelStorageResponse{
				RequestId: request.GetRequestId(),
				Response: &platformv1.ModelStorageResponse_Access{Access: &platformv1.ModelStorageAccess{
					RelativePath: relativePath,
					Url:          origin.AccessURL(dirName, relativePath),
					SizeBytes:    uint64(len(content)),
					SourceId:     "fake-model-storage-source",
					ExpiresAt:    timestamppb.New(time.Now().Add(5 * time.Minute)),
					Checksums:    map[string]string{"sha256": fmt.Sprintf("%x", digest[:])},
				}},
			})
		default:
			channel.Dispatch(&platformv1.ModelStorageResponse{
				RequestId: request.GetRequestId(),
				Error: &platformv1.ErrorDetail{
					Code: "model-storage-error", Message: "no branch", Retryable: false,
				},
			})
		}
		return nil
	}, time.Duration(modelstorage.RequestTimeoutSeconds*float64(time.Second)))
	return channel
}

// newDownloadTestReconciler builds the reconciler, its state store, and the
// model-weights root, and installs the queue factory the way main.go does —
// with the test's manager tuning (small chunks, a fast poll) and trusted
// material. The reconciler's Close (the reconciler's own shutdown path,
// the one main.go calls) is the test's cleanup.
func newDownloadTestReconciler(
	t *testing.T,
	channel *modelstorage.Channel,
	settings config.Settings,
	options downloadStackOptions,
) (*modelweights.Reconciler, *state.Store, string) {
	t.Helper()
	root := filepath.Join(settings.InferenceNodeDataDirectory, modelweights.DirectoryName)
	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("state Initialize() error = %v", err)
	}
	reconciler := modelweights.NewReconciler(modelweights.NewLocation(root), store, nil)
	if err := reconciler.Initialize(context.Background()); err != nil {
		t.Fatalf("the model weights root: %v", err)
	}
	installModelWeightsDownloadQueue(reconciler, channel, settings, nil, options, nil)
	t.Cleanup(reconciler.Close)
	return reconciler, store, root
}

// fastManagerTuning shrinks the chunks and speeds the poll so the tests run
// quickly, the way the engine's own end-to-end test tunes them.
func fastManagerTuning(managerConfig modelweights.ManagerConfig) modelweights.ManagerConfig {
	managerConfig.ChunkSize = 64 * 1024
	managerConfig.PollInterval = 50 * time.Millisecond
	managerConfig.LeaseSeconds = 30
	return managerConfig
}

// onpremWeightSpecOf builds one OnPrem AI model weight spec.
func onpremWeightSpecOf(weightID string) *platformv1.ModelWeightSpec {
	return &platformv1.ModelWeightSpec{
		ModelWeightsCacheKey: weightID,
		Source: &platformv1.CachedFileSetSource{Provider: &platformv1.CachedFileSetSource_OnpremAi{
			OnpremAi: &platformv1.OnpremAiModelSource{Repository: weightID},
		}},
	}
}

// desiredStateWithWeights builds a desired state over the given weights and
// storage policy.
func desiredStateWithWeights(revision uint64, storage *platformv1.ModelStorageSpec, weightIDs ...string) *platformv1.DesiredState {
	desired := &platformv1.DesiredState{
		DesiredStateRevision: revision,
		ModelStorage:         storage,
	}
	for _, weightID := range weightIDs {
		desired.ModelWeights = append(desired.ModelWeights, onpremWeightSpecOf(weightID))
	}
	return desired
}

func verificationOff() *platformv1.ModelStorageSpec {
	return &platformv1.ModelStorageSpec{VerifySignatures: false}
}

func verificationOn() *platformv1.ModelStorageSpec {
	return &platformv1.ModelStorageSpec{
		VerifySignatures: true,
		SigstoreIdentity: "release@onprem.ai",
		SigstoreIssuer:   "https://accounts.google.com",
	}
}

// waitForTerminalTransfer waits on the reconciler's observation — the
// production read path the workload observer polls every interval — until
// one weight's transfer reaches a terminal phase. The completion spans the
// composition's real goroutines and the real queue store with no single
// join to receive, so this is the sanctioned deadline-bounded poll in the
// repo's own helper: the observation is the production read, the failure
// names the weight and what was waited for.
func waitForTerminalTransfer(t *testing.T, reconciler *modelweights.Reconciler, weightID string) modelweights.TransferObservation {
	t.Helper()
	var terminal modelweights.TransferObservation
	testwait.Eventually(t, func() bool {
		for _, transfer := range reconciler.Observe().Transfers {
			if transfer.ResourceID != weightID {
				continue
			}
			switch transfer.Phase {
			case modelweights.TransferPhaseCompleted, modelweights.TransferPhaseFailed, modelweights.TransferPhaseCancelled:
				terminal = transfer
				return true
			}
		}
		return false
	}, fmt.Sprintf("the download transfer for %s to reach a terminal state", weightID))
	return terminal
}

// transferErrorMessage reads a transfer's error message, if any.
func transferErrorMessage(transfer modelweights.TransferObservation) string {
	if transfer.Error == nil {
		return ""
	}
	return transfer.Error.Message
}

// TestModelWeightsDownloadCompositionDownloadsAndReportsReady is the
// end-to-end wiring: a desired weight under a complete policy opens the
// queue lazily, enqueues the weight, a worker claims it, pulls the file in
// chunks through the fake provider's signed URLs, verifies the integrity,
// promotes the directory, finishes the job, and the observation turns READY.
func TestModelWeightsDownloadCompositionDownloadsAndReportsReady(t *testing.T) {
	settings := modelStorageTestSettings(t)
	origin, err := fakecontrolplane.StartFakeModelStorage()
	if err != nil {
		t.Fatalf("StartFakeModelStorage() error = %v", err)
	}
	t.Cleanup(origin.Stop)
	dirName := "org--repo--composition"
	fileA := make([]byte, 256*1024) // 4 chunks of 64 KiB
	for i := range fileA {
		fileA[i] = byte(i % 251)
	}
	fileB := []byte(`{"model_type":"test"}`)
	if err := origin.AddModel(&fakecontrolplane.FakeModel{
		DirName: dirName,
		Files: map[string][]byte{
			"model.safetensors": fileA,
			"config.json":       fileB,
		},
	}); err != nil {
		t.Fatalf("AddModel() error = %v", err)
	}

	channel := modelStorageChannelOverOrigin(origin)
	reconciler, store, root := newDownloadTestReconciler(t, channel, settings,
		downloadStackOptions{tuneManager: fastManagerTuning})
	ctx := context.Background()

	// The complete policy opens the queue on the first reconcile and the
	// weight is enqueued and tracked.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, verificationOff(), dirName)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %d (err %v), want the weight tracked", len(records), err)
	}
	if records[0].DownloadJobID == nil {
		t.Fatal("the tracked weight carries no download job id; the queue never opened")
	}

	// The job runs to completion through the fake provider.
	transfer := waitForTerminalTransfer(t, reconciler, dirName)
	if transfer.Phase != modelweights.TransferPhaseCompleted {
		t.Fatalf("transfer phase = %q (error: %s), want COMPLETED",
			transfer.Phase, transferErrorMessage(transfer))
	}

	// The promoted directory carries the payload and the checksum inventory.
	promoted := filepath.Join(root, "onprem-ai", dirName)
	for _, name := range []string{"model.safetensors", "config.json", "SHA256SUMS"} {
		if _, err := os.Stat(filepath.Join(promoted, name)); err != nil {
			t.Fatalf("the promoted file %s is missing: %v", name, err)
		}
	}
	promotedWeights, err := os.ReadFile(filepath.Join(promoted, "model.safetensors"))
	if err != nil || len(promotedWeights) != len(fileA) {
		t.Fatalf("the promoted weights differ: %d bytes (err %v)", len(promotedWeights), err)
	}

	// The durable queue database lives under the model-weights root, where
	// the queue factory opens it.
	if _, err := os.Stat(filepath.Join(root, modelweights.QueueDatabaseName)); err != nil {
		t.Fatalf("the durable queue database is missing: %v", err)
	}

	// The observation reports the weight READY.
	observation := reconciler.Observe()
	if len(observation.Directories) != 1 ||
		observation.Directories[0].Phase != modelweights.ResourcePhaseReady {
		t.Fatalf("directories = %+v, want one READY", observation.Directories)
	}
}

// TestModelWeightsDownloadCompositionHoldsAnIncompletePolicy is the gating:
// with the control plane's signing policy incomplete, the queue never opens,
// nothing is enqueued, the directory is still tracked, and every desired
// weight reports the gap — then the first complete revision opens the queue
// and the download runs.
func TestModelWeightsDownloadCompositionHoldsAnIncompletePolicy(t *testing.T) {
	settings := modelStorageTestSettings(t)
	origin, err := fakecontrolplane.StartFakeModelStorage()
	if err != nil {
		t.Fatalf("StartFakeModelStorage() error = %v", err)
	}
	t.Cleanup(origin.Stop)
	dirName := "org--repo--held"
	if err := origin.AddModel(&fakecontrolplane.FakeModel{
		DirName: dirName,
		Files:   map[string][]byte{"config.json": []byte(`{"held":true}`)},
	}); err != nil {
		t.Fatalf("AddModel() error = %v", err)
	}

	channel := modelStorageChannelOverOrigin(origin)
	reconciler, store, _ := newDownloadTestReconciler(t, channel, settings,
		downloadStackOptions{tuneManager: fastManagerTuning})
	ctx := context.Background()

	// Verification on with no identity: incomplete. Nothing is enqueued and
	// the gap is reported.
	incomplete := &platformv1.ModelStorageSpec{VerifySignatures: true}
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, incomplete, dirName)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil ||
		outcomes[0].Error.Code != modelweights.ReasonSigningPolicyIncomplete {
		t.Fatalf("outcomes = %+v, want the signing-policy gap on the weight", outcomes)
	}
	records, err := store.ListModelWeightDirectories(ctx)
	if err != nil || len(records) != 1 {
		t.Fatalf("records = %d (err %v), want the weight tracked anyway", len(records), err)
	}
	if records[0].DownloadJobID != nil {
		t.Fatal("a job was enqueued although the policy is incomplete")
	}

	// The next revision completes the policy: the queue opens and the
	// download runs to completion.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2, verificationOff(), dirName)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes = reconciler.SpecOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error != nil {
		t.Fatalf("outcomes = %+v, want the clean enqueue under the complete policy", outcomes)
	}
	transfer := waitForTerminalTransfer(t, reconciler, dirName)
	if transfer.Phase != modelweights.TransferPhaseCompleted {
		t.Fatalf("transfer phase = %q, want COMPLETED (error: %s)",
			transfer.Phase, transferErrorMessage(transfer))
	}
}

// TestModelWeightsDownloadCompositionNamesTheSeamThatCannotOpen: a queue
// database that cannot be opened is reported on every desired weight with
// the seam's complete reason, and the standing defect reaches the error
// report recorder once — the next revision tries again.
func TestModelWeightsDownloadCompositionNamesTheSeamThatCannotOpen(t *testing.T) {
	settings := modelStorageTestSettings(t)
	origin, err := fakecontrolplane.StartFakeModelStorage()
	if err != nil {
		t.Fatalf("StartFakeModelStorage() error = %v", err)
	}
	t.Cleanup(origin.Stop)

	root := filepath.Join(settings.InferenceNodeDataDirectory, modelweights.DirectoryName)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	// A file that is not a database: the open fails with SQLite's own
	// reason.
	if err := os.WriteFile(filepath.Join(root, modelweights.QueueDatabaseName), []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := state.Open(settings.InferenceNodeDatabasePath)
	if err != nil {
		t.Fatalf("state.Open() error = %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Initialize(context.Background(), "", nil); err != nil {
		t.Fatalf("state Initialize() error = %v", err)
	}
	reconciler := modelweights.NewReconciler(modelweights.NewLocation(root), store, nil)
	if err := reconciler.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reconciler.Close)

	type recorded struct{ code, message string }
	var reports []recorded
	reconciler.SetErrorReportRecorder(func(code, message string, retryable bool, context map[string]string) string {
		reports = append(reports, recorded{code: code, message: message})
		return "report-1"
	})
	installModelWeightsDownloadQueue(reconciler, modelStorageChannelOverOrigin(origin),
		settings, nil, downloadStackOptions{}, nil)

	ctx := context.Background()
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, verificationOff(), "org--repo--unopenable")); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	outcomes := reconciler.SpecOutcomes()
	if len(outcomes) != 1 || outcomes[0].Error == nil {
		t.Fatalf("outcomes = %+v, want the queue-unavailable outcome", outcomes)
	}
	message := outcomes[0].Error.Message
	if !strings.Contains(message, "Model downloads could not be started on this node") ||
		!strings.Contains(message, "could not open the model weight download queue") {
		t.Fatalf("message = %q, want the open failure naming the queue seam", message)
	}
	// The standing defect reaches the recorder once.
	if len(reports) != 1 || reports[0].code != modelweights.ReasonDownloadQueueUnavailable {
		t.Fatalf("reports = %+v, want one downloader-defect report", reports)
	}
	if !strings.Contains(reports[0].message, "could not open the model weight download queue") {
		t.Fatalf("report message = %q, want the seam's reason", reports[0].message)
	}
	// The next revision tries again (no crash, no silent success), and the
	// standing defect still coalesces.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2, verificationOff(), "org--repo--unopenable")); err != nil {
		t.Fatalf("the retrying reconcile error = %v", err)
	}
	if len(reports) != 1 {
		t.Fatalf("reports = %d, want the standing defect still coalesced", len(reports))
	}
}

// TestModelWeightsDownloadCompositionReopensUnderANewPolicy: a policy change
// closes the open queue and reopens it with the new verification flags —
// proven behaviorally: one weight downloads without signature verification
// under the first policy, and a second weight under verification-on with no
// signature available fails with the signature requirement only the
// reopened manager carries (a stale verify-off manager would accept it).
func TestModelWeightsDownloadCompositionReopensUnderANewPolicy(t *testing.T) {
	settings := modelStorageTestSettings(t)
	origin, err := fakecontrolplane.StartFakeModelStorage()
	if err != nil {
		t.Fatalf("StartFakeModelStorage() error = %v", err)
	}
	t.Cleanup(origin.Stop)
	unsignedDir := "org--repo--unsigned"
	if err := origin.AddModel(&fakecontrolplane.FakeModel{
		DirName: unsignedDir,
		Files:   map[string][]byte{"config.json": []byte(`{"unsigned":true}`)},
	}); err != nil {
		t.Fatalf("AddModel() error = %v", err)
	}

	channel := modelStorageChannelOverOrigin(origin)
	reconciler, _, _ := newDownloadTestReconciler(t, channel, settings,
		downloadStackOptions{tuneManager: fastManagerTuning})
	ctx := context.Background()

	// Revision 1, verification off: the unsigned model downloads.
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(1, verificationOff(), unsignedDir)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	transfer := waitForTerminalTransfer(t, reconciler, unsignedDir)
	if transfer.Phase != modelweights.TransferPhaseCompleted {
		t.Fatalf("transfer phase = %q, want COMPLETED under verification off (error: %s)",
			transfer.Phase, transferErrorMessage(transfer))
	}

	// Revision 2 turns verification on and adds the same model as a second
	// weight: the queue reopens with the new flags, and the second weight's
	// download fails on the signature the reopened manager now requires.
	secondWeight := unsignedDir + "--again"
	if err := origin.AddModel(&fakecontrolplane.FakeModel{
		DirName: secondWeight,
		Files:   map[string][]byte{"config.json": []byte(`{"unsigned":true}`)},
	}); err != nil {
		t.Fatalf("AddModel() error = %v", err)
	}
	if err := reconciler.Reconcile(ctx, desiredStateWithWeights(2, verificationOn(), unsignedDir, secondWeight)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	transfer = waitForTerminalTransfer(t, reconciler, secondWeight)
	if transfer.Phase != modelweights.TransferPhaseFailed {
		t.Fatalf("transfer phase = %q, want FAILED: the reopened queue requires a signature", transfer.Phase)
	}
	// The snapshot phase refuses the unsigned model with the signature
	// requirement — it checks the listing's metadata before any read — one
	// phase before the pull path's own fetch could run.
	if !strings.Contains(transferErrorMessage(transfer), "model signature is required") {
		t.Fatalf("transfer error = %q, want the signature requirement named", transferErrorMessage(transfer))
	}
}

// TestModelWeightsDownloadCompositionVerifiesSignaturesEndToEnd: with the
// policy verifying signatures and the trusted material injected, a model
// carrying a real Sigstore bundle over its checksum inventory downloads,
// the bundle is verified through the client's verification seam, and the
// promoted directory carries it.
func TestModelWeightsDownloadCompositionVerifiesSignaturesEndToEnd(t *testing.T) {
	settings := modelStorageTestSettings(t)
	origin, err := fakecontrolplane.StartFakeModelStorage()
	if err != nil {
		t.Fatalf("StartFakeModelStorage() error = %v", err)
	}
	t.Cleanup(origin.Stop)
	dirName := "org--repo--signed"
	model := &fakecontrolplane.FakeModel{
		DirName: dirName,
		Files:   map[string][]byte{"model.safetensors": make([]byte, 128*1024)},
	}
	if err := origin.AddModel(model); err != nil {
		t.Fatalf("AddModel() error = %v", err)
	}
	// Sign the model's checksum inventory with the test signer and serve
	// the bundle as the model's signature file. The signature covers the
	// SHA256SUMS AddModel derived, so it is added to the served files after
	// the registration (the origin serves from the same file map the
	// listing and access answers read).
	signer := testsigning.New(t)
	sums, err := origin.SHA256SUMS(dirName)
	if err != nil {
		t.Fatalf("SHA256SUMS() error = %v", err)
	}
	signature := signer.SignedBundle(t, "release@onprem.ai", "https://accounts.google.com", sums)
	model.Files["SHA256SUMS.sigstore.json"] = signature

	channel := modelStorageChannelOverOrigin(origin)
	reconciler, _, root := newDownloadTestReconciler(t, channel, settings, downloadStackOptions{
		trustedMaterial: signer.TrustedRoot(),
		tuneManager:     fastManagerTuning,
	})

	if err := reconciler.Reconcile(context.Background(), desiredStateWithWeights(1, verificationOn(), dirName)); err != nil {
		t.Fatalf("Reconcile() error = %v", err)
	}
	transfer := waitForTerminalTransfer(t, reconciler, dirName)
	if transfer.Phase != modelweights.TransferPhaseCompleted {
		t.Fatalf("transfer phase = %q (error: %s), want COMPLETED with the signature verified",
			transfer.Phase, transferErrorMessage(transfer))
	}
	// The verified bundle is promoted with the directory, byte for byte the
	// bundle the provider served.
	promotedBundle, err := os.ReadFile(filepath.Join(root, "onprem-ai", dirName, "SHA256SUMS.sigstore.json"))
	if err != nil {
		t.Fatalf("the promoted signature bundle is missing: %v", err)
	}
	if len(promotedBundle) != len(signature) {
		t.Fatalf("the promoted bundle has %d bytes, want the served %d", len(promotedBundle), len(signature))
	}
	if string(promotedBundle) != string(signature) {
		t.Fatal("the promoted bundle differs from the served bundle")
	}
}
