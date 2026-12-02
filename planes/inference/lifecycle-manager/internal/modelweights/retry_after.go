// Retry-After header parsing and the backoff computation that honors it.

package modelweights

import (
	"math/rand/v2"
	"net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// parseRetryAfter accepts a seconds count or an HTTP-date, returning the
// non-negative delay or nil when unparseable.
func parseRetryAfter(value string) *float64 {
	return retryAfterAt(value, time.Now())
}

// rfc7231DelaySeconds is RFC 7231's delay-seconds grammar widened only by
// an optional leading minus (negative seconds are clamped to zero below):
// digits with an optional dot and further digits. Deliberately narrower
// than Go's ParseFloat, which accepts exponents, hexadecimal floats, and
// the Inf and NaN names a header must never carry.
var rfc7231DelaySeconds = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

func retryAfterAt(value string, now time.Time) *float64 {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	// RFC 7231's delay-seconds is digits with an optional decimal part.
	// Go's ParseFloat is broader: it accepts exponents ("1e3"),
	// hexadecimal floats ("0x1p-2"), and the names "Inf" and "NaN", none
	// of which an HTTP header may legally carry, and each of which once
	// flowed into a backoff as if the sender had sent it properly. The
	// grammar gates the seconds branch; a value that fails it falls
	// through to the HTTP-date branch, which is the only other legal
	// shape. (A leading minus is outside the grammar too, but negative
	// seconds are clamped to zero, so the sign is admitted and the clamp
	// keeps the delay non-negative.)
	if rfc7231DelaySeconds.MatchString(value) {
		if seconds, err := strconv.ParseFloat(value, 64); err == nil {
			if seconds < 0 {
				seconds = 0
			}
			return &seconds
		}
	}
	// HTTP-date: the delay is the parsed date's distance from now.
	if parsed, err := mail.ParseDate(value); err == nil {
		delay := parsed.Sub(now).Seconds()
		if delay < 0 {
			delay = 0
		}
		return &delay
	}
	return nil
}

// backoffDelayWithRetryAfter is the jittered exponential backoff, floored
// by the Retry-After value when present. cap = min(maximum, initial *
// 2^attempt); jitter = uniform [0, cap); return min(maximum, max(jitter,
// retry_after or 0)).
func backoffDelayWithRetryAfter(attempt int, initial, maximum float64, retryAfter *float64) float64 {
	return retryDelay(attempt, initial, maximum, retryAfter, rand.Float64()) //nolint:gosec // backoff jitter, never credential material
}

// retryDelay is the deterministic policy over an explicit uniform [0, 1)
// sample. Production sampling lives at the caller, outside this calculation.
func retryDelay(attempt int, initial, maximum float64, retryAfter *float64, sample float64) float64 {
	exponential := initial
	for range attempt {
		exponential *= 2
		if exponential > maximum {
			exponential = maximum
			break
		}
	}
	cap := exponential
	if cap > maximum {
		cap = maximum
	}
	// Jitter: uniform [0, cap).
	jitter := sample * cap
	delay := jitter
	if retryAfter != nil && *retryAfter > delay {
		delay = *retryAfter
	}
	if delay > maximum {
		delay = maximum
	}
	return delay
}
