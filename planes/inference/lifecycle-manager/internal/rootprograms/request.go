package rootprograms

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/version"
)

const (
	// requestFieldRequestID and requestFieldRelease are the only two names a
	// request may use. They are the request file's whole contract: the
	// inference node's updater writes them and this program reads them, and
	// nothing else crosses that boundary. They are defined once, beside the
	// writer.
	requestFieldRequestID = updater.RootProgramsRequestFieldRequestID
	requestFieldRelease   = updater.RootProgramsRequestFieldRelease

	// maxRequestFileBytes bounds what one request file may hold. A request names
	// an identifier and a release version, so a few kilobytes is generous; a
	// larger file is not a request, and root must not read an unbounded file into
	// memory because an account it does not trust wrote one.
	maxRequestFileBytes = 64 * 1024

	// maxRequestValueBytes bounds one field's text. Both values are short by
	// their own definitions (a request identifier, and X.Y.Z or X.Y.Z-rc.N), so a
	// longer one is neither of them, and refusing it early keeps a refusal's
	// reason from quoting megabytes of whatever was written there.
	maxRequestValueBytes = 1024
)

// request is what the inference node asks the root updater to do: install the
// programs that run as root from one named release. The two fields are the whole
// of it, and a request that asks for anything else, or names anything else, is
// refused. The request is read here and nowhere else: what the root updater
// writes back is the answer, not a richer exchange.
type request struct {
	// requestID is the inference node's own name for this update, echoed in the
	// answer so the waiting update recognizes it as its own.
	requestID string
	// release is the release the root-run programs are to come from.
	release version.ReleaseVersion
}

// refusal is a request root will not act on, with the reason in operator words.
// It is an answer, not a failure of this program: the run that produces one ends
// well and leaves the result file behind, which is what separates a refusal from
// a crash for the version kept beside this one
// (docs/architecture/inference-node-root-program-updates.md).
type refusal struct {
	reason string
}

func (r *refusal) Error() string { return r.reason }

// readRequest reads and validates the request file of one install.
//
// A file that is not there at all is not a refusal: nothing was received, so
// there is nothing to answer, and an answer naming no request would be an answer
// to some other update. Anything that arrived but is not a request is a refusal,
// and the returned request carries the identifier and release the file managed to
// name even then: a request refused for naming one field too many still names the
// update it belongs to, and the answer is only useful to the waiting update if it
// says so.
func readRequest(deps Dependencies) (request, error) {
	path := deps.path(deps.Layout.RootProgramsRequestFile)
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return request{}, fmt.Errorf(
				"no request to update this inference node's root-run programs was found at %s, so nothing was installed; "+
					"a run with no request is a defect in the software that starts it, not something to fix on this machine",
				deps.Layout.RootProgramsRequestFile)
		}
		return request{}, fmt.Errorf("could not read the request to update this inference node's root-run programs at %s: %w",
			deps.Layout.RootProgramsRequestFile, err)
	}
	// The request's directory belongs to the service account, so a link there is
	// one that account placed. Root reads the file the layout names, not what a
	// link points at: following it would hand the contents of some other file, and
	// any error about those contents, to the account that placed the link.
	if info.Mode()&os.ModeSymlink != 0 {
		return request{}, &refusal{reason: fmt.Sprintf(
			"the request file %s is a link to something else, and a request is read where it is written, not through a link",
			deps.Layout.RootProgramsRequestFile)}
	}
	if !info.Mode().IsRegular() {
		return request{}, &refusal{reason: fmt.Sprintf(
			"the request at %s is not a plain file, so there is no request to read",
			deps.Layout.RootProgramsRequestFile)}
	}
	if info.Size() > maxRequestFileBytes {
		return request{}, &refusal{reason: fmt.Sprintf(
			"the request file %s is %d bytes, longer than any request to update an inference node's root-run programs can be, so it was not read",
			deps.Layout.RootProgramsRequestFile, info.Size())}
	}
	file, err := os.Open(path) //nolint:gosec // the path is the layout's own, and the entry was just checked to be a plain file
	if err != nil {
		return request{}, fmt.Errorf("could not open the request at %s: %w", deps.Layout.RootProgramsRequestFile, err)
	}
	defer func() { _ = file.Close() }()
	body, err := io.ReadAll(io.LimitReader(file, maxRequestFileBytes))
	if err != nil {
		return request{}, fmt.Errorf("could not read the request at %s: %w", deps.Layout.RootProgramsRequestFile, err)
	}
	return parseRequest(body)
}

// parseRequest reads one request file's body with the strictness this boundary
// needs: the two fields, each of its own kind, and nothing else. It is strict
// rather than tolerant because the writer is the service account, which the design
// assumes an attacker may fully control: a field nobody defined, the same field
// twice, and a second value after the object are each a way to make root act on
// something the inference node never asked for, so each one is refused.
//
// The first problem found is the refusal, and a field that is wrong on its own does
// not stop the scan, so the fields that are individually sound still come back and
// the answer can name the update it refused. A request that is broken structurally,
// where a field name appears twice or a value is cut short, cannot be scanned
// further at all and stops there: what came before the break is still carried.
func parseRequest(body []byte) (request, error) {
	var parsed request
	if len(bytes.TrimSpace(body)) == 0 {
		return request{}, &refusal{reason: "the request is an empty file, so there is nothing to read from it"}
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	reason := ""
	refuse := func(format string, args ...any) {
		if reason == "" {
			reason = fmt.Sprintf(format, args...)
		}
	}

	start, err := decoder.Token()
	if err != nil {
		return request{}, &refusal{reason: fmt.Sprintf("the request could not be read as JSON: %v", err)}
	}
	if open, ok := start.(json.Delim); !ok || open != '{' {
		return request{}, &refusal{reason: "the request is one value rather than a set of named fields, so it names no release to install"}
	}

	seen := map[string]int{}
	for decoder.More() {
		nameToken, err := decoder.Token()
		if err != nil {
			refuse("the request ends in the middle of a field name: %v", err)
			break
		}
		name, ok := nameToken.(string)
		if !ok {
			refuse("a field name in the request is not a name")
			break
		}
		seen[name]++
		if seen[name] > 1 {
			refuse("the request names %q twice, so which one was meant cannot be decided", name)
			break
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			refuse("the request ends in the middle of its field %q: %v", name, err)
			break
		}
		switch name {
		case requestFieldRequestID:
			text, err := requestFieldText(value, name)
			if err != nil {
				refuse("%v", err)
				continue
			}
			parsed.requestID = text
		case requestFieldRelease:
			text, err := requestFieldText(value, name)
			if err != nil {
				refuse("%v", err)
				continue
			}
			release, err := version.ParseReleaseVersion(text)
			if err != nil {
				refuse("%v", err)
				continue
			}
			parsed.release = release
		default:
			refuse("the request names %q, and a request to update an inference node's root-run programs holds only %s and %s",
				name, requestFieldRequestID, requestFieldRelease)
		}
	}
	if _, err := decoder.Token(); err != nil {
		refuse("the request is not closed: %v", err)
	} else if decoder.More() {
		refuse("the request holds more than one value, and only one is ever written")
	}

	if reason == "" {
		switch {
		case seen[requestFieldRequestID] == 0:
			reason = fmt.Sprintf("the request names no %s, so an answer could not be matched back to the update that asked", requestFieldRequestID)
		case strings.TrimSpace(parsed.requestID) == "":
			reason = fmt.Sprintf("the request's %s is empty, so an answer could not be matched back to the update that asked", requestFieldRequestID)
		case seen[requestFieldRelease] == 0:
			reason = fmt.Sprintf("the request names no %s, so there is no release to install the root-run programs from", requestFieldRelease)
		}
	}
	if reason != "" {
		return parsed, &refusal{reason: reason}
	}
	return parsed, nil
}

// requestFieldText reads one request field's text, refusing anything that is not a
// short piece of text with a reason that names the field it came from. The value is
// never quoted back in full: it came from an account this design assumes is
// compromised, and a refusal is about which field is wrong, not about its content.
func requestFieldText(value json.RawMessage, name string) (string, error) {
	if len(value) > maxRequestValueBytes {
		return "", fmt.Errorf("the request's %s is %d bytes, longer than any %s can be", name, len(value), name)
	}
	var text string
	if err := json.Unmarshal(value, &text); err != nil {
		return "", fmt.Errorf("the request's %s is not a piece of text", name)
	}
	return text, nil
}
