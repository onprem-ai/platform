package main

// A replica container's seccomp filter reaches this program as the Docker
// Engine API has it: the filter's text in HostConfig.SecurityOpt
// ("seccomp=<JSON>"). Podman's Docker-compatible API takes the value for the
// path of a file and refuses the container; only its newest releases read
// the text as well (measured: text refused by Podman 5.4.0, 5.8.2 and 6.1.3
// and read by 6.2.1, a path read by 5.4.0, 5.8.2 and 6.2.1).
//
// So on Podman the container admission control hands the engine the filter
// as a file: its own copy of the admitted filter, written beside its listen
// socket, and the path of that copy in place of the text. The inference node
// sends the same request on both engines and the admission rule stays one
// comparison of text. The copy is this program's and sits in a directory
// only root writes, so no file the inference node's service account can
// change is ever read as a filter.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/iouringseccomp"
)

// seccompFilterDirectoryName is the directory of the filter files, beside
// the listen socket: on an installed node that is root's runtime directory,
// which the service account's group reads and only root writes.
const seccompFilterDirectoryName = "seccomp-filters"

// seccompFilterFiles writes the admitted seccomp filters as files for an
// engine that reads a filter only from a file.
type seccompFilterFiles struct {
	directory string
}

// newSeccompFilterFiles answers the writer for Podman, or nil for an engine
// that reads the filter's text: its creations are forwarded as they came.
func newSeccompFilterFiles(engine, listenPath string) *seccompFilterFiles {
	if engine != enginePodman {
		return nil
	}
	return &seccompFilterFiles{directory: filepath.Join(filepath.Dir(listenPath), seccompFilterDirectoryName)}
}

// asFilePath answers an admitted container creation with its seccomp
// filter's text replaced by the path of this program's copy of that filter,
// which it writes first. A creation without a security option is answered as
// it came. Every other field keeps the bytes the admission checked.
func (f *seccompFilterFiles) asFilePath(body []byte) ([]byte, error) {
	var request map[string]json.RawMessage
	if err := json.Unmarshal(body, &request); err != nil {
		return nil, fmt.Errorf("the creation request is not a JSON object: %w", err)
	}
	var hostConfig map[string]json.RawMessage
	if raw, present := request["HostConfig"]; present {
		if err := json.Unmarshal(raw, &hostConfig); err != nil {
			return nil, fmt.Errorf("the creation request's HostConfig is not a JSON object: %w", err)
		}
	}
	raw, present := hostConfig["SecurityOpt"]
	if !present {
		return body, nil
	}
	var options []string
	if err := json.Unmarshal(raw, &options); err != nil {
		return nil, fmt.Errorf("the creation request's HostConfig.SecurityOpt is not a list of strings: %w", err)
	}
	for index, option := range options {
		fileName, content, admitted := iouringseccomp.FilterOfSecurityOption(option)
		if !admitted {
			return nil, fmt.Errorf("the creation request's security option %d is not an admitted seccomp filter, so there is no file to give Podman for it", index)
		}
		path, err := f.write(fileName, content)
		if err != nil {
			return nil, err
		}
		options[index] = iouringseccomp.SecurityOptionOfFile(path)
	}
	var err error
	if hostConfig["SecurityOpt"], err = json.Marshal(options); err != nil {
		return nil, fmt.Errorf("the creation request's security options could not be written: %w", err)
	}
	if request["HostConfig"], err = json.Marshal(hostConfig); err != nil {
		return nil, fmt.Errorf("the creation request's HostConfig could not be written: %w", err)
	}
	rewritten, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("the creation request could not be written: %w", err)
	}
	return rewritten, nil
}

// write makes the file of one admitted filter hold exactly its content and
// answers its path. It looks at every creation, so a file that was removed
// or changed since the last one is put back before the engine reads it. The
// file replaces the old one in one step: the engine never reads half of it.
func (f *seccompFilterFiles) write(fileName string, content []byte) (string, error) {
	path := filepath.Join(f.directory, fileName)
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, content) {
		return path, nil
	}
	if err := os.MkdirAll(f.directory, 0o755); err != nil {
		return "", fmt.Errorf("could not create the directory %s for the seccomp filter Podman reads as a file: %w", f.directory, err)
	}
	temporary, err := os.CreateTemp(f.directory, fileName+".*")
	if err != nil {
		return "", fmt.Errorf("could not write the seccomp filter %s, which Podman reads as a file: %w", path, err)
	}
	defer func() { _ = os.Remove(temporary.Name()) }()
	if _, err := temporary.Write(content); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("could not write the seccomp filter %s, which Podman reads as a file: %w", path, err)
	}
	if err := temporary.Chmod(0o644); err != nil {
		_ = temporary.Close()
		return "", fmt.Errorf("could not make the seccomp filter %s readable for Podman: %w", path, err)
	}
	if err := temporary.Close(); err != nil {
		return "", fmt.Errorf("could not write the seccomp filter %s, which Podman reads as a file: %w", path, err)
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return "", fmt.Errorf("could not put the seccomp filter %s in place, which Podman reads as a file: %w", path, err)
	}
	return path, nil
}
