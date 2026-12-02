package transport

import (
	"crypto/sha1" //nolint:gosec // RFC 6455's accept key is defined over SHA-1; a test fixture computes it
	"encoding/base64"
	"errors"
	"testing"
	"time"
)

func secWebSocketAcceptForTest(key string) string {
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11")) //nolint:gosec // RFC 6455
	return base64.StdEncoding.EncodeToString(sum[:])
}

func TestTheFirstReconnectIsImmediate(t *testing.T) {
	backoff := NewBackoff()
	backoff.random = func() float64 { return 0.999 }
	if wait := backoff.Wait(nil); wait != 0 {
		t.Fatalf("the first attempt waits %s", wait)
	}
}

func TestFailedAttemptsWaitWithFullJitterUpToTheCeiling(t *testing.T) {
	backoff := NewBackoff()
	backoff.random = func() float64 { return 1 }
	failure := errors.New("refused")
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 10 * time.Second,
		10 * time.Second}
	for index, ceiling := range want {
		if wait := backoff.Wait(failure); wait != ceiling {
			t.Fatalf("attempt %d waits %s, want ceiling %s", index+1, wait, ceiling)
		}
	}
	backoff.random = func() float64 { return 0 }
	if wait := backoff.Wait(failure); wait != 0 {
		t.Fatalf("full jitter starts at zero, got %s", wait)
	}
}

func TestAnEstablishedConnectionStartsTheBackoffOver(t *testing.T) {
	backoff := NewBackoff()
	backoff.random = func() float64 { return 1 }
	failure := errors.New("refused")
	backoff.Wait(failure)
	backoff.Wait(failure)
	backoff.Established()
	if wait := backoff.Wait(failure); wait != time.Second {
		t.Fatalf("after an established connection a failure waits %s, want the first ceiling", wait)
	}
	if wait := backoff.Wait(nil); wait != 0 {
		t.Fatalf("an ended connection's reconnect waits %s", wait)
	}
}

func TestRateAdmissionAdmitsTheRateAndAsksTheRestToWait(t *testing.T) {
	admission := NewRateAdmission(3)
	now := time.Unix(1000, 0)
	admission.now = func() time.Time { return now }
	admission.random = func() float64 { return 0.5 }
	for index := range 3 {
		if admitted, _ := admission.Allow(); !admitted {
			t.Fatalf("connection %d of the burst was refused", index+1)
		}
	}
	admitted, wait := admission.Allow()
	if admitted {
		t.Fatal("a connection beyond the rate was admitted")
	}
	if wait != 3*time.Second {
		t.Fatalf("the refusal asks for %s, want 3s (1 + 0.5 x 4)", wait)
	}
	now = now.Add(time.Second / 2)
	if admitted, _ := admission.Allow(); !admitted {
		t.Fatal("a token refilled after half a second (1.5 tokens at 3 per second) was not used")
	}
	if admitted, _ := admission.Allow(); admitted {
		t.Fatal("the half token left over was admitted")
	}
}

func TestRetryAfterIsBounded(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"3": 3 * time.Second, "": 0, "soon": 0, "-1": 0, "3600": MaxRetryAfter,
	} {
		if got := parseRetryAfter(value); got != want {
			t.Fatalf("Retry-After %q: %s, want %s", value, got, want)
		}
	}
}
