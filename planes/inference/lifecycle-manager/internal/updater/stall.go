package updater

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"
)

// downloadStallLimit is how long a download may send no data. It bounds the
// silence, never the whole download: a slow connection may take its time.
const downloadStallLimit = time.Minute

// fetch requests one URL and reads its body up to maxBytes+1. It fails once the
// service has sent no data for the stall limit; http.Client's Timeout is not used,
// because it bounds the whole request and would end a slow download that moves.
func (e *Executor) fetch(ctx context.Context, url string, maxBytes int64) (status int, body []byte, err error) {
	limit := e.stallLimit
	if limit <= 0 {
		limit = downloadStallLimit
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stalled := fmt.Errorf("the download service sent no data for %s", limit)
	silence := time.AfterFunc(limit, func() { cancel(stalled) })
	defer silence.Stop()

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	response, err := e.httpClient().Do(request)
	if err == nil {
		defer func() { _ = response.Body.Close() }()
		silence.Reset(limit)
		body, err = io.ReadAll(io.LimitReader(&movingReader{response.Body, silence, limit}, maxBytes+1))
	}
	if err != nil {
		if context.Cause(ctx) == stalled { //nolint:errorlint // the cause is this call's own value, never wrapped
			err = stalled
		}
		return 0, nil, err
	}
	return response.StatusCode, body, nil
}

// movingReader restarts the silence timer with every read that brought data.
type movingReader struct {
	io.Reader
	silence *time.Timer
	limit   time.Duration
}

func (r *movingReader) Read(buffer []byte) (int, error) {
	count, err := r.Reader.Read(buffer)
	if count > 0 {
		r.silence.Reset(r.limit)
	}
	return count, err
}
