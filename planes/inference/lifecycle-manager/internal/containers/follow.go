// The container log follow: a container's recent log lines and then every
// new line as the container writes it, for a console log follow
// (docs/proposals/console-log-follow.md). Read-only, like the evidence
// reads beside it.

package containers

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// followLineMaximumBytes bounds one followed line held while its newline has
// not arrived: a container that writes without newlines is cut into lines of
// this size rather than held whole.
const followLineMaximumBytes = 64 * 1024

// followReadChunkBytes is how much is read from the stream at a time.
const followReadChunkBytes = 32 * 1024

// FollowContainerLogs is GET
// /containers/{id}/logs?follow=1&stdout=1&stderr=1&tail=<n>&timestamps=0:
// the container's last `tail` log lines, then every line it writes, each
// handed to onLine as it arrives with the stream it arrived on. It returns
// when the container's log ends — Docker ends a follow when the container
// stops or is removed — with nil, when ctx ends with ctx's error, for a
// container that does not exist with a *DockerNotFoundError, and on a failed
// read with the complete reason.
//
// Unlike the other streaming calls here, no idle watchdog bounds the
// silence between lines: a serving model may say nothing for hours, and a
// quiet model is exactly what an operator following it expects to see. The
// caller's context is the only bound — the follow's lease and its stop.
//
// onLine runs on this call's goroutine and must not block for long: the
// daemon's stream waits while it runs.
func (c *EngineClient) FollowContainerLogs(
	ctx context.Context, containerID string, tail int, onLine func(LogLine),
) error {
	return c.streamContainerLogs(ctx, containerID, url.Values{
		"follow":     {"1"},
		"stdout":     {"1"},
		"stderr":     {"1"},
		"tail":       {fmt.Sprintf("%d", max(tail, 0))},
		"timestamps": {"0"},
	}, onLine)
}

// TimedLogLine is one container log line and when the container wrote it, by
// the container engine's own record.
type TimedLogLine struct {
	LogLine
	At time.Time
}

// ContainerLogWindow selects the lines one ReadContainerLogs reads. A zero
// Since or Until leaves that side open; Tail bounds the read to the log's
// last lines before the times are looked at, and zero reads every line.
type ContainerLogWindow struct {
	Since time.Time
	Until time.Time
	Tail  int
}

// ReadContainerLogs is GET /containers/{id}/logs?timestamps=1 without a
// follow: the lines the log holds now within the window, oldest first, each
// handed to onLine with its time as it is read, so a log of any length costs
// no memory here. It answers as FollowContainerLogs does, and the caller's
// context is its only bound too.
func (c *EngineClient) ReadContainerLogs(
	ctx context.Context, containerID string, window ContainerLogWindow, onLine func(TimedLogLine),
) error {
	query := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}}
	if !window.Since.IsZero() {
		query.Set("since", formatDockerSince(window.Since.UnixNano()))
	}
	if !window.Until.IsZero() {
		query.Set("until", formatDockerSince(window.Until.UnixNano()))
	}
	if window.Tail > 0 {
		query.Set("tail", fmt.Sprintf("%d", window.Tail))
	}
	var lastAt time.Time
	return c.streamContainerLogs(ctx, containerID, query, func(line LogLine) {
		stamp, text, _ := strings.Cut(line.Text, " ")
		if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			lastAt = at
			line.Text = text
		}
		// A piece without a time is the rest of a line longer than
		// followLineMaximumBytes: it was written when its first piece was.
		if line.Text != "" {
			onLine(TimedLogLine{LogLine: line, At: lastAt})
		}
	})
}

// streamContainerLogs is one GET /containers/{id}/logs, its lines handed to
// onLine as they arrive.
func (c *EngineClient) streamContainerLogs(
	ctx context.Context, containerID string, query url.Values, onLine func(LogLine),
) error {
	path := "/containers/" + containerID + "/logs"
	rawURL := "http://docker.invalid" + negotiatedAPIPrefix + path + "?" + query.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return &dockerAPIError{Method: http.MethodGet, Path: path, Detail: err.Error()}
	}
	response, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &dockerAPIError{Method: http.MethodGet, Path: path, Detail: err.Error()}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode >= http.StatusBadRequest {
		payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
		if response.StatusCode == http.StatusNotFound {
			// The container is gone: a fact the follower words for the
			// operator, with Docker's own reason kept beside it.
			return &DockerNotFoundError{What: fmt.Sprintf(
				"container %s (Docker API GET %s returned HTTP 404: %s)",
				containerID, path, strings.TrimSpace(string(payload)))}
		}
		return &dockerAPIError{
			Method:     http.MethodGet,
			Path:       path,
			StatusCode: response.StatusCode,
			Detail:     strings.TrimSpace(string(payload)),
		}
	}
	decoder := &followLogDecoder{onLine: onLine}
	chunk := make([]byte, followReadChunkBytes)
	for {
		read, readErr := response.Body.Read(chunk)
		if read > 0 {
			if decodeErr := decoder.feed(chunk[:read]); decodeErr != nil {
				return &dockerAPIError{
					Method: http.MethodGet, Path: path, StatusCode: response.StatusCode, Detail: decodeErr.Error(),
				}
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				decoder.flush()
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return &dockerAPIError{
				Method: http.MethodGet, Path: path, StatusCode: response.StatusCode, Detail: readErr.Error(),
			}
		}
	}
}

// followLogDecoder decodes a followed log incrementally: the multiplexed
// non-TTY framing (one 8-byte header per frame) or a TTY container's raw
// text, decided by the stream's first byte exactly as looksFramed decides a
// whole payload. A frame, or a line, that has not arrived whole yet is held
// until it has; empty lines are dropped, as DecodeDockerLogLines drops
// them.
type followLogDecoder struct {
	onLine   func(LogLine)
	decided  bool
	framed   bool
	pending  []byte
	carryOut map[LogStream][]byte
}

func (d *followLogDecoder) feed(data []byte) error {
	d.pending = append(d.pending, data...)
	if !d.decided {
		if len(d.pending) == 0 {
			return nil
		}
		isStreamType := d.pending[0] == 0 || d.pending[0] == 1 || d.pending[0] == 2
		if isStreamType && len(d.pending) < 8 {
			return nil // too short to tell a header from text yet
		}
		d.decided = true
		d.framed = looksFramed(d.pending)
	}
	if !d.framed {
		d.appendText(LogStreamUnspecified, d.pending)
		d.pending = d.pending[:0]
		return nil
	}
	for len(d.pending) >= 8 {
		size := int64(binary.BigEndian.Uint32(d.pending[4:8]))
		if size > ContainerLogLimitBytes {
			return fmt.Errorf("the container log stream announced a frame of %d bytes, beyond the %d-byte bound", size, ContainerLogLimitBytes)
		}
		end := 8 + int(size)
		if len(d.pending) < end {
			return nil // the rest of the frame is still on its way
		}
		d.appendText(logStreamOfFrame(d.pending[0]), d.pending[8:end])
		d.pending = append(d.pending[:0], d.pending[end:]...)
	}
	return nil
}

// appendText adds one stream's text and emits every complete line; a line
// that grows past the bound is emitted in pieces.
func (d *followLogDecoder) appendText(stream LogStream, text []byte) {
	if d.carryOut == nil {
		d.carryOut = map[LogStream][]byte{}
	}
	carry := make([]byte, 0, len(d.carryOut[stream])+len(text))
	carry = append(carry, d.carryOut[stream]...)
	carry = append(carry, text...)
	for {
		index := bytes.IndexByte(carry, '\n')
		if index < 0 {
			break
		}
		d.emit(stream, carry[:index])
		carry = carry[index+1:]
	}
	for len(carry) >= followLineMaximumBytes {
		d.emit(stream, carry[:followLineMaximumBytes])
		carry = carry[followLineMaximumBytes:]
	}
	d.carryOut[stream] = append([]byte(nil), carry...)
}

// flush emits the lines whose newline never came: the log ended.
func (d *followLogDecoder) flush() {
	if !d.decided && len(d.pending) > 0 {
		d.appendText(LogStreamUnspecified, d.pending)
		d.pending = nil
	}
	for _, stream := range []LogStream{LogStreamUnspecified, LogStreamStdout, LogStreamStderr} {
		if carry := d.carryOut[stream]; len(carry) > 0 {
			d.emit(stream, carry)
			d.carryOut[stream] = nil
		}
	}
}

func (d *followLogDecoder) emit(stream LogStream, line []byte) {
	text := strings.TrimSuffix(string(line), "\r")
	if text == "" {
		return
	}
	d.onLine(LogLine{Stream: stream, Text: text})
}
