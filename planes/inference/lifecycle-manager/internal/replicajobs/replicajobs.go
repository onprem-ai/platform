// Package replicajobs runs one-off jobs next to inference service replicas.
// A job is a deployment plan whose compose file runs once: the node waits
// until it holds the plan's files (the control plane sends them with the file
// transfer, as for a replica), reads the compose file in the job subset
// (reconciliation/job_plan.go), and runs its one service to its end on the
// replica's own network, so it reaches the replica's containers by their
// names. The node knows nothing of what a job does: it keeps the job's output
// lines and how it ended, and answers them to the control plane.
//
// The node holds each replica's latest job in memory, and nothing else: no
// row, no file. A job is gone when its replica is removed or the node's
// service restarts.
package replicajobs

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/containers"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/deploymentplans"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/reconciliation"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// The refusal codes: contract vocabulary (InferenceServiceReplicaJobResult).
const (
	codeReplicaNotFound    = "replica-job-replica-not-found"
	codeAlreadyRunning     = "replica-job-already-running"
	codeRuntimeUnreachable = "replica-job-runtime-unreachable"
	codeInvalidRequest     = "replica-job-invalid-request"
	codeInMaintenance      = "replica-job-node-in-maintenance"
	// codeJobFailed is the code of a job's own failure (the job's `failure`).
	codeJobFailed = "replica-job-failed"

	// The cancellation codes: why a CANCELLED job was stopped. Contract
	// vocabulary (InferenceServiceReplicaJob.cancellation).
	CancellationCancelRequested       = "cancel-requested"
	CancellationReplicaStopped        = "replica-stopped"
	CancellationReplicaReplaced       = "replica-replaced"
	CancellationStoppedForMaintenance = "stopped-for-maintenance"
	CancellationStoppedForRestart     = "stopped-for-restart"
)

// Bounds of a job's output and of a request.
const (
	maximumOutputLines     = 100_000
	maximumOutputLineBytes = 64 * 1024
	failureMessageLength   = 4000
	// maximumAnswerLines bounds one read's answer: a reader that follows a
	// job asks again from where the answer ended.
	maximumAnswerLines = 5_000
)

// planPollInterval is how often a job waiting for its plan's files looks
// again; the files of a job plan are a few kilobytes and arrive in seconds.
const planPollInterval = time.Second

// planWaitLimit is how long a job waits for its plan's files before it fails
// with what it still waited for.
const planWaitLimit = 10 * time.Minute

// cachedFileSetPollInterval is how often a job waiting for its cached file
// sets looks again; the job has no time limit for them, as a replica has
// none for its weights, and its output says what it waits for.
const cachedFileSetPollInterval = 5 * time.Second

// Dependencies are what a runner needs from the node.
type Dependencies struct {
	InferenceNodeID string
	// ReplicaOutputSources answers which containers a replica runs now (the
	// replica reconciler's ReplicaOutputSources).
	ReplicaOutputSources func(inferenceServiceReplicaID string) reconciliation.ReplicaOutputSources
	// Engine runs the job container; nil on a node without a container
	// runtime.
	Engine containers.ReplicaJobEngine
	// DeploymentPlans holds the plans' files, the replicas' and the jobs'.
	// Required with Engine.
	DeploymentPlans *deploymentplans.Store
	Logger          *slog.Logger
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// TakesWork answers "" while the node takes new work, else why it does
	// not (its maintenance). Nil: the node always takes work.
	TakesWork func() string
	// CachedFileSets answers each cached file set's phase and message by its
	// `<provider>/<cache_key>` (the replicas' readiness source), and where
	// the cache keeps them on this machine. Nil on a node whose jobs mount
	// nothing: a start that lists a set is refused.
	CachedFileSets     reconciliation.ArtifactReadinessSource
	CachedFileSetsRoot func() string
	// ReaderGroupID is the reader group's id, a decimal string, that every job
	// container gets as its one supplementary group, so it reads the cached
	// file sets mounted into it whatever user its image runs as. Empty on a
	// machine without the group: the job gets none.
	ReaderGroupID string
}

// Runner holds every replica's latest job and runs them.
type Runner struct {
	dependencies Dependencies
	mu           sync.Mutex
	jobs         map[string]*job
	// group joins every job's goroutine (Wait).
	group sync.WaitGroup
}

// job is one job. Its fields are guarded by the runner's mutex.
type job struct {
	message *platformv1.InferenceServiceReplicaJob
	// lines are the kept output lines; the first is line `dropped`.
	lines   []*platformv1.InferenceServiceReplicaJobOutputLine
	dropped uint32
	cancel  context.CancelFunc
	// cancellation is why the job is being stopped, set before cancel is
	// called; finish records it on a CANCELLED job.
	cancellation *platformv1.ErrorDetail
	// done is closed when the job's goroutine ended and its container is gone.
	done chan struct{}
}

// New builds a runner. A runner with an engine and no plan store is a wiring
// defect of the composition root, refused at startup.
func New(dependencies Dependencies) *Runner {
	if dependencies.Engine != nil && dependencies.DeploymentPlans == nil {
		panic("replicajobs.New: an engine without the deployment plan store cannot run a job's plan")
	}
	if dependencies.Logger == nil {
		dependencies.Logger = slog.Default()
	}
	if dependencies.Now == nil {
		dependencies.Now = time.Now
	}
	return &Runner{dependencies: dependencies, jobs: map[string]*job{}}
}

// Wait returns once every job started so far has ended.
func (r *Runner) Wait() { r.group.Wait() }

// Handle answers one command. ctx bounds the jobs this command starts: the
// node's lifetime, never the management stream's, so a job survives a
// reconnect.
func (r *Runner) Handle(ctx context.Context, request *platformv1.InferenceServiceReplicaJobRequest) *platformv1.InferenceServiceReplicaJobResult {
	result := &platformv1.InferenceServiceReplicaJobResult{RequestId: request.GetRequestId()}
	switch command := request.GetCommand().(type) {
	case *platformv1.InferenceServiceReplicaJobRequest_Start:
		result.Job, result.Error = r.start(ctx, command.Start)
	case *platformv1.InferenceServiceReplicaJobRequest_Read:
		result.Job = r.read(command.Read.GetInferenceServiceReplicaId(), command.Read.GetFirstOutputLine())
	case *platformv1.InferenceServiceReplicaJobRequest_Cancel:
		result.Job = r.cancel(command.Cancel.GetInferenceServiceReplicaId())
	default:
		result.Error = refusal(codeInvalidRequest, "The request names no command: start, read or cancel.")
	}
	return result
}

// EndForReplica ends the replica's running job, if any, and returns once its
// container is gone: the replica is about to be released, and its network
// cannot be removed while the container uses it. The job ends CANCELLED with
// the cancellation the release reason names; its output stays readable until
// the next job of the replica.
func (r *Runner) EndForReplica(inferenceServiceReplicaID string, why reconciliation.ReplicaReleaseReason) {
	r.stop(inferenceServiceReplicaID, cancellationFor(why))
}

// cancellationFor is the cancellation a job gets when its replica is released.
func cancellationFor(why reconciliation.ReplicaReleaseReason) *platformv1.ErrorDetail {
	switch why {
	case reconciliation.ReplicaReleaseReplaced:
		return &platformv1.ErrorDetail{Code: CancellationReplicaReplaced,
			Message: "The job was stopped because its replica was replaced by a new one. Start the job again once the new replica runs."}
	case reconciliation.ReplicaReleaseMaintenance:
		return MaintenanceCancellation("")
	default:
		return &platformv1.ErrorDetail{Code: CancellationReplicaStopped,
			Message: "The job was stopped because its replica was stopped (undeployed, or no longer placed on this inference node)."}
	}
}

// maintenanceReasonWords are the maintenance reasons in operator words.
var maintenanceReasonWords = map[string]string{
	"operator-requested": "requested by an operator",
	"software-update":    "for its software update",
	"machine-shutdown":   "because its machine shuts down",
}

// MaintenanceCancellation is the cancellation of a job the node stopped for
// its maintenance; reason, when not empty, is the maintenance's reason code
// ("operator-requested"), said in operator words.
func MaintenanceCancellation(reason string) *platformv1.ErrorDetail {
	message := "The inference node stopped this job for maintenance. Start the job again once maintenance ends."
	if words, known := maintenanceReasonWords[reason]; known {
		message = "The inference node stopped this job for maintenance " + words + ". Start the job again once maintenance ends."
	}
	return &platformv1.ErrorDetail{Code: CancellationStoppedForMaintenance, Message: message}
}

// RestartCancellation is the cancellation of a job the node stopped because
// its own software stops: a restart, an update, or a stop of its service.
// A job runs on its own context so it outlives a reconnect; a stopping
// process would otherwise wait for it, and an update would wait as long.
// Jobs are kept in the process only, so the control plane reads this only
// while the process still answers; afterwards it finds no job.
func RestartCancellation() *platformv1.ErrorDetail {
	return &platformv1.ErrorDetail{Code: CancellationStoppedForRestart,
		Message: "The inference node's software stopped (a restart, a software update, or a stop of its service), which stops every running job. Start the job again once the inference node is connected."}
}

// WaitForRunningJobs returns once no job runs, or when ctx ends (then with
// its error).
func (r *Runner) WaitForRunningJobs(ctx context.Context) error {
	for {
		r.mu.Lock()
		var waiting chan struct{}
		for _, existing := range r.jobs {
			if existing.message.GetState() == platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING {
				waiting = existing.done
				break
			}
		}
		r.mu.Unlock()
		if waiting == nil {
			return nil
		}
		select {
		case <-waiting:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// StopAll stops every running job with the cancellation and returns once
// StopAll stops every running job with the cancellation, side by side, and
// returns once their containers are gone or ctx ends (then with its error):
// a job's container stop is bounded on its own, and the caller's deadline
// bounds the wait. Every stop is awaited and none cancels another, which is
// a gather (sync.WaitGroup), not errgroup's first-error cancellation.
func (r *Runner) StopAll(ctx context.Context, cancellation *platformv1.ErrorDetail) error {
	r.mu.Lock()
	replicaIDs := make([]string, 0, len(r.jobs))
	for replicaID := range r.jobs {
		replicaIDs = append(replicaIDs, replicaID)
	}
	r.mu.Unlock()
	var stops sync.WaitGroup
	for _, replicaID := range replicaIDs {
		stops.Add(1)
		go func() {
			defer stops.Done()
			r.stop(replicaID, cancellation)
		}()
	}
	stopped := make(chan struct{})
	go func() {
		stops.Wait()
		close(stopped)
	}()
	select {
	case <-stopped:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("stopping %d running job(s): %w", len(replicaIDs), ctx.Err())
	}
}

// stop ends the replica's running job with the cancellation, and returns
// once its container is gone.
func (r *Runner) stop(inferenceServiceReplicaID string, cancellation *platformv1.ErrorDetail) {
	r.mu.Lock()
	existing, ok := r.jobs[inferenceServiceReplicaID]
	if !ok || existing.done == nil {
		r.mu.Unlock()
		return
	}
	if existing.message.GetState() == platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING &&
		existing.cancellation == nil {
		existing.cancellation = cancellation
	}
	existing.cancel()
	done := existing.done
	r.mu.Unlock()
	<-done
}

// snapshot answers the job with its output lines from firstLine on, bounded.
// Called under the runner's mutex.
func (j *job) snapshot(firstLine uint32) *platformv1.InferenceServiceReplicaJob {
	answer := proto.CloneOf(j.message)
	answer.OutputLinesDropped = j.dropped
	first := max(firstLine, j.dropped)
	answer.FirstOutputLine = first
	offset := int(first - j.dropped)
	if offset < len(j.lines) {
		end := min(len(j.lines), offset+maximumAnswerLines)
		answer.OutputLines = make([]*platformv1.InferenceServiceReplicaJobOutputLine, 0, end-offset)
		for _, line := range j.lines[offset:end] {
			answer.OutputLines = append(answer.OutputLines, proto.CloneOf(line))
		}
	}
	return answer
}

func (r *Runner) read(inferenceServiceReplicaID string, firstLine uint32) *platformv1.InferenceServiceReplicaJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	existing, ok := r.jobs[inferenceServiceReplicaID]
	if !ok {
		return nil
	}
	return existing.snapshot(firstLine)
}

func (r *Runner) cancel(inferenceServiceReplicaID string) *platformv1.InferenceServiceReplicaJob {
	r.mu.Lock()
	existing, ok := r.jobs[inferenceServiceReplicaID]
	if !ok {
		r.mu.Unlock()
		return nil
	}
	running := existing.message.GetState() == platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING
	done := existing.done
	if running {
		if existing.cancellation == nil {
			existing.cancellation = &platformv1.ErrorDetail{Code: CancellationCancelRequested,
				Message: "The job was cancelled on request."}
		}
		existing.cancel()
	}
	r.mu.Unlock()
	if running {
		// The answer is the ended job: the stop is at most the runtime's
		// stop timeout away.
		<-done
	}
	return r.read(inferenceServiceReplicaID, 0)
}

func (r *Runner) start(ctx context.Context, start *platformv1.StartInferenceServiceReplicaJob) (*platformv1.InferenceServiceReplicaJob, *platformv1.ErrorDetail) {
	reference, problem := validateStart(start)
	if problem != "" {
		return nil, refusal(codeInvalidRequest, problem)
	}
	replicaID := start.GetInferenceServiceReplicaId()
	if r.dependencies.TakesWork != nil {
		if why := r.dependencies.TakesWork(); why != "" {
			return nil, refusal(codeInMaintenance, why)
		}
	}
	if r.dependencies.Engine == nil {
		return nil, refusal(codeRuntimeUnreachable,
			"This inference node runs no container runtime, so it cannot run a job container.")
	}
	if len(start.GetCachedFileSetMounts()) > 0 && (r.dependencies.CachedFileSets == nil || r.dependencies.CachedFileSetsRoot == nil) {
		return nil, refusal(codeInvalidRequest,
			"The job request was refused: this inference node keeps no cached file sets, so it cannot mount any into a job.")
	}

	sources := r.dependencies.ReplicaOutputSources(replicaID)
	if !sources.Tracked {
		return nil, refusal(codeReplicaNotFound, fmt.Sprintf("This inference node runs no replica %s.", replicaID))
	}
	if len(sources.Containers) == 0 {
		return nil, refusal(codeReplicaNotFound, fmt.Sprintf(
			"Replica %s runs no container right now (it is starting, stopping, or runs as a direct process), so no job can run next to it.",
			replicaID))
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.jobs[replicaID]; ok &&
		existing.message.GetState() == platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING {
		return nil, refusal(codeAlreadyRunning, fmt.Sprintf(
			"A job runs next to replica %s already (job %s, started %s). Wait for it to end or cancel it, then start again.",
			replicaID, existing.message.GetInferenceServiceReplicaJobId(),
			existing.message.GetStartedAt().AsTime().UTC().Format(time.RFC3339)))
	}
	current := &job{
		message: &platformv1.InferenceServiceReplicaJob{
			InferenceServiceReplicaJobId: uuid.NewString(),
			InferenceServiceReplicaId:    replicaID,
			State:                        platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_RUNNING,
			StartedAt:                    timestamppb.New(r.dependencies.Now()),
		},
		done: make(chan struct{}),
	}
	runContext, cancel := context.WithCancel(context.WithoutCancel(ctx))
	current.cancel = cancel
	r.jobs[replicaID] = current
	r.group.Add(1)
	go func() {
		defer r.group.Done()
		defer close(current.done)
		defer cancel()
		r.execute(runContext, current, start.GetInferenceServiceReplicaId(), reference, start.GetCachedFileSetMounts())
	}()
	return current.snapshot(0), nil
}

func validateStart(start *platformv1.StartInferenceServiceReplicaJob) (deploymentplans.Reference, string) {
	if start.GetInferenceServiceReplicaId() == "" {
		return deploymentplans.Reference{}, "The job request was refused: inference_service_replica_id is empty."
	}
	reference, err := deploymentplans.ReferenceFromProtobuf(start.GetDeploymentPlan())
	if err != nil {
		return deploymentplans.Reference{}, "The job request was refused: " + err.Error() + "."
	}
	if !deploymentplans.IsJobFormat(reference.FormatVersion) {
		return deploymentplans.Reference{}, fmt.Sprintf(
			"The job request was refused: deployment plan %s is format version %d; a job plan is format version %d or %d.",
			reference.Digest, reference.FormatVersion, deploymentplans.JobFormatVersion, deploymentplans.JobMountsFormatVersion)
	}
	seen := map[string]bool{}
	for _, mount := range start.GetCachedFileSetMounts() {
		if seen[mount] {
			return deploymentplans.Reference{}, fmt.Sprintf(
				"The job request was refused: cached_file_set_mounts names %s twice.", mount)
		}
		seen[mount] = true
	}
	return reference, ""
}

func refusal(code, message string) *platformv1.ErrorDetail {
	return &platformv1.ErrorDetail{
		Code:    code,
		Message: redaction.RedactSensitiveDetailLine(message, failureMessageLength),
	}
}

// execute waits for the job's plan, runs its container to its end and records
// how it ended.
func (r *Runner) execute(ctx context.Context, current *job, replicaID string, reference deploymentplans.Reference, listedMounts []string) {
	logger := r.dependencies.Logger.With(
		"inference_service_replica_id", replicaID,
		"inference_service_replica_job_id", current.message.GetInferenceServiceReplicaJobId(),
		"deployment_plan_digest", reference.Digest)
	logger.Info("the replica job started")
	plan, err := r.awaitPlan(ctx, replicaID, reference, listedMounts)
	if err != nil {
		r.finish(current, containers.ReplicaJobExit{Stopped: ctx.Err() != nil}, err, logger)
		return
	}
	if err := r.awaitCachedFileSets(ctx, current, listedMounts); err != nil {
		r.finish(current, containers.ReplicaJobExit{Stopped: ctx.Err() != nil}, err, logger)
		return
	}
	var mounts []containers.ReplicaJobMount
	for _, mount := range plan.Mounts {
		mounts = append(mounts, containers.ReplicaJobMount{
			HostPath:      r.dependencies.CachedFileSetsRoot() + "/" + mount.CachedFileSetPath,
			ContainerPath: mount.ContainerPath,
		})
	}
	r.mu.Lock()
	current.message.Image = plan.Image
	r.mu.Unlock()
	container := containers.ReplicaJobContainer{
		InferenceNodeID:              r.dependencies.InferenceNodeID,
		InferenceServiceReplicaID:    replicaID,
		InferenceServiceReplicaJobID: current.message.GetInferenceServiceReplicaJobId(),
		Image:                        plan.Image,
		Entrypoint:                   plan.Entrypoint,
		Command:                      plan.Command,
		Environment:                  plan.Environment,
		Mounts:                       mounts,
		ReaderGroupID:                r.dependencies.ReaderGroupID,
	}
	exit, err := containers.RunReplicaJobContainer(ctx, r.dependencies.Engine, container, func(line containers.LogLine) {
		r.mu.Lock()
		defer r.mu.Unlock()
		current.append(line)
	})
	r.finish(current, exit, err, logger)
}

// awaitPlan waits until the node holds the plan's files, then reads its
// compose file. A cancel while it waits ends the wait.
func (r *Runner) awaitPlan(ctx context.Context, replicaID string, reference deploymentplans.Reference, listedMounts []string) (*reconciliation.JobPlanContainer, error) {
	deadline := r.dependencies.Now().Add(planWaitLimit)
	for {
		plan, waiting, err := reconciliation.JobPlanFromHeld(ctx, r.dependencies.DeploymentPlans, replicaID, reference, listedMounts)
		if err != nil {
			return nil, fmt.Errorf("the job's plan cannot be run: %w", err)
		}
		if waiting == "" {
			return plan, nil
		}
		if !r.dependencies.Now().Before(deadline) {
			return nil, fmt.Errorf(
				"the job's plan did not arrive within %s: %s. Check under Servers that the inference node is "+
					"connected, then start the job again", planWaitLimit, waiting)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("the job was cancelled while it waited for its plan: %s", waiting)
		case <-time.After(planPollInterval):
		}
	}
}

// awaitCachedFileSets waits until every listed cached file set is ready, and
// says in the job's output what it waits for, each time that changes. A set
// whose download FAILED ends the wait with the download's own reason; a set
// the node does not track yet is waited for (the desired state that requests
// it may still be on its way). A cancel ends the wait.
func (r *Runner) awaitCachedFileSets(ctx context.Context, current *job, listedMounts []string) error {
	if len(listedMounts) == 0 {
		return nil
	}
	said := ""
	for {
		readiness, err := r.dependencies.CachedFileSets(ctx)
		if err != nil {
			return fmt.Errorf("could not read the state of the job's cached file sets: %w", err)
		}
		var waiting []string
		for _, path := range listedMounts {
			phase, tracked := readiness.ModelWeightDirectories[path]
			switch {
			case phase == "RESOURCE_PHASE_READY":
			case phase == "RESOURCE_PHASE_FAILED":
				return fmt.Errorf("the cached file set %s the job reads could not be downloaded: %s",
					path, cmp.Or(readiness.ModelWeightMessages[path], "the download gave no reason"))
			case !tracked:
				waiting = append(waiting, path+" (not requested on this inference node yet)")
			default:
				waiting = append(waiting, path+" ("+strings.ToLower(strings.TrimPrefix(phase, "RESOURCE_PHASE_"))+")")
			}
		}
		if len(waiting) == 0 {
			return nil
		}
		if line := "Waiting for the cached file sets the job reads: " + strings.Join(waiting, ", "); line != said {
			said = line
			r.mu.Lock()
			current.append(containers.LogLine{Stream: containers.LogStreamStdout, Text: line})
			r.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("the job was cancelled while it waited for its cached file sets: %s", strings.Join(waiting, ", "))
		case <-time.After(cachedFileSetPollInterval):
		}
	}
}

// finish records how the job ended.
func (r *Runner) finish(current *job, exit containers.ReplicaJobExit, err error, logger *slog.Logger) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current.message.FinishedAt = timestamppb.New(r.dependencies.Now())
	switch {
	case exit.Stopped:
		current.message.State = platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_CANCELLED
		// Every path that stops a job (cancel, stop) names why before it
		// cancels: the job's context is detached from the node's, so nothing
		// else stops it.
		current.message.Cancellation = current.cancellation
		if err == nil {
			current.message.ExitCode = proto.Int32(int32(exit.ExitCode)) //nolint:gosec // exit codes fit 32 bits
		}
	case err != nil:
		current.message.State = platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_FAILED
		current.message.Failure = refusal(codeJobFailed, err.Error())
	case exit.ExitCode != 0 || exit.StateError != "":
		current.message.State = platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_FAILED
		current.message.ExitCode = proto.Int32(int32(exit.ExitCode)) //nolint:gosec // exit codes fit 32 bits
		reason := fmt.Sprintf("The job container exited with code %d", exit.ExitCode)
		if exit.StateError != "" {
			reason += " (" + exit.StateError + ")"
		}
		current.message.Failure = refusal(codeJobFailed, reason+current.tail())
	default:
		current.message.State = platformv1.InferenceServiceReplicaJobState_INFERENCE_SERVICE_REPLICA_JOB_STATE_SUCCEEDED
		current.message.ExitCode = proto.Int32(0)
	}
	logger.Info("the replica job ended", "state", current.message.GetState().String())
}

// append keeps one output line, redacted and bounded, and lets the oldest go
// past the bound. Called under the runner's mutex.
func (j *job) append(line containers.LogLine) {
	stream := "stdout"
	if line.Stream == containers.LogStreamStderr {
		stream = "stderr"
	}
	text := redaction.RedactSensitiveText(line.Text, maximumOutputLineBytes)
	if len(text) > maximumOutputLineBytes {
		text = text[:maximumOutputLineBytes]
	}
	j.lines = append(j.lines, &platformv1.InferenceServiceReplicaJobOutputLine{Stream: stream, Text: text})
	if len(j.lines) > maximumOutputLines {
		excess := len(j.lines) - maximumOutputLines
		j.lines = append([]*platformv1.InferenceServiceReplicaJobOutputLine(nil), j.lines[excess:]...)
		j.dropped += uint32(excess) //nolint:gosec // bounded by maximumOutputLines
	}
}

// tail is the last output lines, for a failure's reason. Called under the
// runner's mutex.
func (j *job) tail() string {
	const tailLines = 20
	if len(j.lines) == 0 {
		return ""
	}
	start := max(0, len(j.lines)-tailLines)
	texts := make([]string, 0, len(j.lines)-start)
	for _, line := range j.lines[start:] {
		texts = append(texts, line.GetText())
	}
	return ". The job's last output: " + strings.Join(texts, " | ")
}
