// The read-only Docker Engine API surface the error report collector issues:
// a container's last N log lines, and the daemon's events in a closed window.
// New file beside engine.go — the reconciliation agents' work is untouched;
// everything here is evidence gathering, so collecting an error report
// package never changes the node's state.

package containers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// logTailChunkBytes is how much of a container log is read per call while the
// response streams: the bound is enforced as the body arrives, never by
// reading the whole log and cutting it afterwards.
const logTailChunkBytes = 65536

// ContainerLogsTail is GET /containers/{id}/logs?stdout=1&stderr=1&tail=<n>:
// the last `tail` lines of a container's log, at most
// ContainerLogLimitBytes. Asking the daemon for exactly the tail an error
// report package holds is cheaper and more truthful than reading the whole
// log and cutting it here.
//
// The response is streamed and the read stops at the limit. `tail` is a line
// count, and a line has no maximum length: a container that logged a gigabyte
// without a newline must not be pulled into this process whole before
// anything bounded it.
//
// The payload is returned exactly as Docker framed it: a non-TTY log frames
// every chunk behind an 8-byte header, and the caller — the error report
// collector — decodes it through DecodeDockerLogs, the one decoder every
// reader of that endpoint shares.
//
// A STREAMING call: the idle watchdog bounds silence between chunks, never
// the total — a log tail that keeps arriving never times out, and one that
// goes silent for the call timeout is cancelled with the complete reason.
func (c *EngineClient) ContainerLogsTail(
	ctx context.Context, containerID string, tail int,
) ([]byte, error) {
	path := "/containers/" + containerID + "/logs"
	query := url.Values{"stdout": {"1"}, "stderr": {"1"}}
	if tail > 0 {
		query.Set("tail", fmt.Sprintf("%d", tail))
	}
	interval := c.idleInterval()
	ctx, watchdog := withIdleTimeout(ctx, interval)
	defer watchdog.stop()
	rawURL := "http://docker.invalid" + negotiatedAPIPrefix + path + "?" + query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, &dockerAPIError{Method: http.MethodGet, Path: path, Detail: err.Error()}
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, &dockerAPIError{Method: http.MethodGet, Path: path,
			Detail: streamFailureDetail("log bytes", interval, err, watchdog.idleDeadlineExpired())}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode >= http.StatusBadRequest {
		payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return nil, &dockerAPIError{
			Method:     http.MethodGet,
			Path:       path,
			StatusCode: response.StatusCode,
			Detail:     strings.TrimSpace(string(payload)),
		}
	}
	body := make([]byte, 0, logTailChunkBytes)
	chunk := make([]byte, logTailChunkBytes)
	for {
		read, readErr := response.Body.Read(chunk)
		if read > 0 {
			watchdog.notifyRead()
			body = append(body, chunk[:read]...)
			if len(body) >= ContainerLogLimitBytes {
				// The first ContainerLogLimitBytes and nothing more: the
				// package cap is applied from the head later, so the tail an
				// operator reads is bounded once here and bounded again by
				// the trim, never buffered unbounded in between. The cap
				// lands at an arbitrary byte, so it is moved to the last
				// complete frame boundary: a torn frame fed to the decoder
				// once surfaced as the raw binary framing in operator
				// evidence.
				body = TrimToCompleteFrames(body[:ContainerLogLimitBytes])
				break
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			return nil, &dockerAPIError{
				Method:     http.MethodGet,
				Path:       path,
				StatusCode: response.StatusCode,
				Detail:     streamFailureDetail("log bytes", interval, readErr, watchdog.idleDeadlineExpired()),
			}
		}
	}
	return body, nil
}

// DaemonEvents is GET /events?since=<s>&until=<u>: the Docker daemon's events
// in a closed time window, each decoded into a RuntimeEvent. `until` is required —
// without it /events streams forever, and the collector has a 60-second
// budget for everything it does.
//
// A STREAMING call: the daemon holds the response open until `until`,
// sending an event each time one occurs, so the idle watchdog bounds
// silence between events, never the total. A quiet window still closes on
// its own at `until`; a daemon that goes silent mid-window for longer than
// the call timeout is cancelled with the complete reason.
//
// A line that does not parse becomes an event of its own rather than being
// dropped, so the timeline never hides a gap: the event names the parse
// failure and the window's start, and a line that parses to something other
// than an object says what Docker sent instead.
func (c *EngineClient) DaemonEvents(
	ctx context.Context, sinceUnixSeconds, untilUnixSeconds int64,
) ([]RuntimeEvent, error) {
	path := "/events"
	query := url.Values{
		"since": {fmt.Sprintf("%d", sinceUnixSeconds)},
		"until": {fmt.Sprintf("%d", untilUnixSeconds)},
	}
	interval := c.idleInterval()
	ctx, watchdog := withIdleTimeout(ctx, interval)
	defer watchdog.stop()
	rawURL := "http://docker.invalid" + negotiatedAPIPrefix + path + "?" + query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, &dockerAPIError{Method: http.MethodGet, Path: path, Detail: err.Error()}
	}
	response, err := c.http.Do(request)
	if err != nil {
		return nil, &dockerAPIError{Method: http.MethodGet, Path: path,
			Detail: streamFailureDetail("daemon events", interval, err, watchdog.idleDeadlineExpired())}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode >= http.StatusBadRequest {
		payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		return nil, &dockerAPIError{
			Method:     http.MethodGet,
			Path:       path,
			StatusCode: response.StatusCode,
			Detail:     strings.TrimSpace(string(payload)),
		}
	}
	// The window's payload is bounded the way the previous non-streaming
	// read bounded it (the do() path's ContainerLogLimitBytes reader); the
	// stream is read chunk by chunk so each delivered byte notifies the
	// idle watchdog.
	payload := make([]byte, 0, logTailChunkBytes)
	chunk := make([]byte, logTailChunkBytes)
	for {
		read, readErr := response.Body.Read(chunk)
		if read > 0 {
			watchdog.notifyRead()
			payload = append(payload, chunk[:read]...)
			if len(payload) >= ContainerLogLimitBytes {
				payload = payload[:ContainerLogLimitBytes]
				break
			}
		}
		if readErr != nil {
			if readErr != io.EOF {
				return nil, &dockerAPIError{
					Method:     http.MethodGet,
					Path:       path,
					StatusCode: response.StatusCode,
					Detail:     streamFailureDetail("daemon events", interval, readErr, watchdog.idleDeadlineExpired()),
				}
			}
			break
		}
	}
	events := []RuntimeEvent{}
	for _, line := range strings.Split(string(payload), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var parsed any
		if err := json.Unmarshal([]byte(line), &parsed); err != nil {
			events = append(events, unreadableRuntimeEvent(fmt.Sprintf("%T: %v", err, err), sinceUnixSeconds))
			continue
		}
		if object, ok := parsed.(map[string]any); ok {
			events = append(events, decodeRuntimeEvent(object))
			continue
		}
		events = append(events, unreadableRuntimeEvent(fmt.Sprintf(
			"Docker sent a Docker daemon event that is not an object, but a %T: %s",
			parsed, strings.TrimSpace(line),
		), sinceUnixSeconds))
	}
	return events, nil
}
