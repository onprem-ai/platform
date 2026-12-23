package hostlog

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// ReplicaOutputQuery is one read of what a replica's processes printed.
type ReplicaOutputQuery struct {
	InferenceServiceReplicaID string
	// Since and Until bound the window; a zero time leaves that side open.
	Since time.Time
	Until time.Time
	// NewestLineCount is the most lines of one process the answer can use:
	// a reader that can start at the newest ones skips the older.
	NewestLineCount int
}

// ReplicaOutputLine is one line a replica's process printed.
type ReplicaOutputLine struct {
	At time.Time
	// ProcessName is the container's name from the deploy profile, or
	// "engine" for a replica that runs as a plain process.
	ProcessName string
	Text        string
}

// ReplicaOutputReader hands every line the replica's processes printed in
// the window to onLine, each process's lines oldest first. It answers a
// *ReplicaOutputUnavailableError for a replica that has no readable output
// (internal/replicaoutput implements it).
type ReplicaOutputReader func(ctx context.Context, query ReplicaOutputQuery, onLine func(ReplicaOutputLine)) error

// ReplicaOutputUnavailableError is why a replica has no output to read, in
// operator words, and the steps that change it.
type ReplicaOutputUnavailableError struct {
	Cause string
	Fix   []string
}

func (e *ReplicaOutputUnavailableError) Error() string { return e.Cause }

// ansiSequence is a terminal's color or cursor sequence: a read log is plain
// text, so a pattern matches the words and not their color.
var ansiSequence = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

// readReplicaOutput reads one replica's output: the newest lines within the
// bounds, the processes' lines merged by time.
func (r *reader) readReplicaOutput(
	ctx context.Context, request *platformv1.HostLogReadRequest,
) (*platformv1.HostLogReadResult, *refusal) {
	const notRead = "The replica's output was not read."
	replicaID := request.GetInferenceServiceReplicaId()
	if replicaID == "" {
		return nil, refused(requestInvalidCode, notRead, "the request names no replica.")
	}
	query := ReplicaOutputQuery{InferenceServiceReplicaID: replicaID}
	if request.GetSince() != nil {
		query.Since = request.GetSince().AsTime()
	}
	if request.GetUntil() != nil {
		query.Until = request.GetUntil().AsTime()
		if query.Until.Before(query.Since) {
			return nil, refused(requestInvalidCode, notRead, "the window ends before it starts.")
		}
	}
	if r.dependencies.ReplicaOutput == nil {
		return nil, refused(ReadFailedCode, notRead, "this inference node was built without a reader of replica output.")
	}
	maxLines, maxBytes := boundsOf(int(request.GetMaxLines()), int(request.GetMaxBytes()))
	// One line more than the answer holds, so a longer log says it was cropped.
	query.NewestLineCount = maxLines + 1
	readContext, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	// One tail per process: a process read last must not push out the newer
	// lines of one read first.
	tails := map[string]*lineTail{}
	err := r.dependencies.ReplicaOutput(readContext, query, func(line ReplicaOutputLine) {
		if line.At.Before(query.Since) || (!query.Until.IsZero() && !line.At.Before(query.Until)) {
			return
		}
		tail, known := tails[line.ProcessName]
		if !known {
			tail = newLineTail(maxLines, maxBytes)
			tails[line.ProcessName] = tail
		}
		tail.add(redaction.RedactSensitiveDetailLine(
			line.At.UTC().Format(lineTimeLayout)+" "+line.ProcessName+": "+ansiSequence.ReplaceAllString(line.Text, ""),
			lineMaximumCodePoints))
	})
	if unavailable := (*ReplicaOutputUnavailableError)(nil); errors.As(err, &unavailable) {
		return nil, refused(replicaOutputUnavailableCode, notRead, unavailable.Cause, unavailable.Fix...)
	}
	if errors.Is(readContext.Err(), context.DeadlineExceeded) && err != nil {
		return nil, refused(ReadFailedCode, notRead, fmt.Sprintf(
			"the log was not read to its end within %s: %v", readTimeout, err),
			"Read the newest lines: leave until out.")
	}
	if err != nil {
		return nil, refused(ReadFailedCode, notRead, err.Error())
	}
	lines, cropped := mergeByTime(tails, maxLines, maxBytes)
	return &platformv1.HostLogReadResult{
		ObservedAt: timestamppb.New(r.dependencies.Now()),
		Lines:      lines,
		Cropped:    cropped,
	}, nil
}

// mergeByTime is the processes' lines as one log: ordered by time, a
// process's own order kept, the newest within the bounds.
func mergeByTime(tails map[string]*lineTail, maxLines, maxBytes int) ([]string, bool) {
	var all []string
	cropped := false
	for _, name := range slices.Sorted(maps.Keys(tails)) {
		lines, dropped := tails[name].result()
		all = append(all, lines...)
		cropped = cropped || dropped
	}
	slices.SortStableFunc(all, func(a, b string) int {
		return cmp.Compare(a[:len(lineTimeLayout)], b[:len(lineTimeLayout)])
	})
	merged := newLineTail(maxLines, maxBytes)
	for _, line := range all {
		merged.add(line)
	}
	lines, dropped := merged.result()
	return lines, cropped || dropped
}
