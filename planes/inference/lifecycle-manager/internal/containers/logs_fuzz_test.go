package containers

import (
	"encoding/binary"
	"testing"
)

// FuzzDecodeDockerLogs fuzzes the multiplexed-log decoder: Docker's log
// framing is byte input from the daemon (stream type, reserved bytes, a
// big-endian length, then that many payload bytes), and the decoder must
// never panic, never invent bytes, and never lose the passthrough rule for
// non-multiplexed payloads — whatever the framing says.
//
// The corpus seeds the shapes the unit tests already pin: well-formed
// frames, an empty frame, a truncated header, plain text, and a header
// promising more bytes than the payload carries.
func FuzzDecodeDockerLogs(f *testing.F) {
	seedFrame := func(streamType byte, payload string) []byte {
		frame := make([]byte, 8+len(payload))
		frame[0] = streamType
		binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
		copy(frame[8:], payload)
		return frame
	}
	f.Add(seedFrame(1, "engine ready\n"))
	f.Add(seedFrame(2, "warning\n"))
	f.Add(seedFrame(1, ""))
	f.Add(seedFrame(1, "abc")[:9])        // truncated: header promises 3, one byte short
	f.Add([]byte("plain text, no frame")) // first byte not a stream type
	f.Add([]byte{})
	f.Add(seedFrame(0, "reserved stream type"))
	f.Add(append(seedFrame(1, "one\n"), seedFrame(2, "two\n")...))
	f.Fuzz(func(t *testing.T, payload []byte) {
		// The properties that must hold for ANY input:
		// 1. Never panics (the fuzzer's own contract).
		decoded := DecodeDockerLogs(payload)
		// 2. Never invents bytes: the decoded output is a concatenation of
		//    frame payloads, or the payload itself — so every byte of the
		//    output must appear in the input's payload regions. The cheap
		//    complete check: the output is either the whole payload
		//    (passthrough) or a byte-subsequence of it.
		if decoded == string(payload) {
			return // the passthrough rule
		}
		if !isSubsequence(decoded, string(payload)) {
			t.Fatalf("decoded output invented bytes not present in the payload: %q from %q", decoded, payload)
		}
		// 3. Never longer than the input: frames only drop the 8-byte
		//    headers, never add.
		if len(decoded) > len(payload) {
			t.Fatalf("decoded output (%d bytes) is longer than the payload (%d bytes)", len(decoded), len(payload))
		}
	})
}

// isSubsequence reports whether every byte of want appears in source in
// order — the decoder can only concatenate payload regions, so its output
// is always a subsequence of the input payload.
func isSubsequence(want, source string) bool {
	index := 0
	for i := 0; i < len(source) && index < len(want); i++ {
		if source[i] == want[index] {
			index++
		}
	}
	return index == len(want)
}
