package containers

import (
	"encoding/json"
	"strings"
	"testing"
)

// FuzzParsePullEvent fuzzes the pull-progress parser: the /images/create
// stream is newline-delimited JSON from the Docker daemon, and a malformed
// or hostile line must surface as a complete, non-panicking error carrying
// the line — never a crash, never a silent skip.
func FuzzParsePullEvent(f *testing.F) {
	f.Add(`{"status":"Pulling fs layer","id":"layer-1"}`)
	f.Add(`{"status":"Downloading","id":"layer-1","progressDetail":{"current":10,"total":100}}`)
	f.Add(`{"error":"unauthorized: authentication required"}`)
	f.Add(`{"errorDetail":{"message":"denied"},"error":"denied"}`)
	f.Add(`not json at all`)
	f.Add(`{"status":42}`)
	f.Add(`{"id":["not","a","string"]}`)
	f.Add(``)
	f.Add(`{"progressDetail":{"current":"not a number","total":1}}`)
	f.Add(`{"status":"","id":""}`)
	f.Fuzz(func(t *testing.T, line string) {
		event, err := parsePullEvent(strings.TrimSpace(line))
		if err != nil {
			// The error must carry the complete line Docker sent — the
			// operator reads Docker's own text, not a class name.
			// An error event carries Docker's message whole instead, and
			// DockerErrorText is that message alone.
			if strings.Contains(err.Error(), strings.TrimSpace(line)) {
				return
			}
			var raw map[string]any
			if json.Unmarshal([]byte(strings.TrimSpace(line)), &raw) != nil {
				t.Fatalf("error %q does not carry the offending line %q", err.Error(), line)
			}
			message, _ := raw["error"].(string)
			if detail, _ := raw["errorDetail"].(map[string]any); message == "" && detail != nil {
				message, _ = detail["message"].(string)
			}
			if message == "" || DockerErrorText(err) != message {
				t.Fatalf("error %q carries neither the offending line %q nor Docker's message %q", err.Error(), line, message)
			}
			return
		}
		// A parsed event is a faithful image of what the line carries
		// under "status": a JSON string is itself — including an explicit
		// empty one (Docker sent it) — and any other JSON value is carried
		// as its JSON spelling, the line's own bytes, never an invented
		// empty. A line that is not JSON at all must not parse as a
		// success.
		var raw map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &raw) != nil {
			t.Fatalf("a non-JSON line %q parsed as a successful event", line)
		}
		if statusValue, has := raw["status"]; has {
			status, isString := statusValue.(string)
			if !isString {
				rendered, err := json.Marshal(statusValue)
				if err != nil {
					t.Fatalf("a status value %+v that json.Marshal refuses came out of json.Unmarshal", statusValue)
				}
				status = string(rendered) // the parser's raw-value carry, pinned here
			}
			if event.Status != status {
				t.Fatalf("event status %q is not the line's status %q", event.Status, status)
			}
		}
	})
}
