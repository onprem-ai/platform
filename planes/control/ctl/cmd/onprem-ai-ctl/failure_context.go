package main

import (
	"bufio"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/version"
)

// machineFact is one fact of the machine a failure happened on: its key in
// the report's error context, and its words in the Context line.
type machineFact struct {
	key, value string
}

// failureContext is the Context line under a failure's Report: the code, the
// moment and the machine. Most people send support the text they see, not the
// report's file, so the line makes that text enough to place the failure: which
// build, on which system, with which engine and which SELinux mode. The report
// keeps the same facts in its error context.
func failureContext(code string, now time.Time, facts []machineFact) string {
	words := []string{code, now.UTC().Format("2006-01-02 15:04:05") + " UTC"}
	for _, fact := range facts {
		words = append(words, fact.value)
	}
	return strings.Join(words, ", ")
}

// factsByKey are the facts as the report's error context keeps them.
func factsByKey(facts []machineFact) map[string]string {
	byKey := make(map[string]string, len(facts))
	for _, fact := range facts {
		byKey[fact.key] = fact.value
	}
	return byKey
}

// machineFacts reads what this machine is, from files and from each engine
// command's own --version, never from the engine's socket: a failure is often
// an engine that does not answer, and the line must not wait for it. A fact
// that could not be read says so instead of being left out.
func machineFacts() []machineFact {
	facts := []machineFact{
		{"program_build", "onprem-ai-ctl " + releaseIdentity()},
		{"operating_system_name", operatingSystem() + " " + runtime.GOARCH},
		{"engine_commands", engine.CommandVersions()},
	}
	if runtime.GOOS == "linux" {
		facts = append(facts, machineFact{"selinux", selinuxMode()})
	}
	user := "as root"
	if uid := os.Geteuid(); uid != 0 {
		user = fmt.Sprintf("as uid %d", uid)
	}
	return append(facts, machineFact{"user", user})
}

// releaseIdentity is the exact build: the release candidate it was built as,
// else the release with the words that say it was built as none.
func releaseIdentity() string {
	if version.ReleaseCandidateVersion != "" {
		return version.ReleaseCandidateVersion
	}
	return version.StableReleaseVersion + " (not built as a release candidate)"
}

// operatingSystem is the system's own name for itself: PRETTY_NAME of
// /etc/os-release on Linux, else the kernel's name.
func operatingSystem() string {
	file, err := os.Open("/etc/os-release")
	if err != nil {
		return runtime.GOOS
	}
	defer func() { _ = file.Close() }()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		if value, ok := strings.CutPrefix(scanner.Text(), "PRETTY_NAME="); ok {
			return strings.Trim(value, `"'`)
		}
	}
	return runtime.GOOS
}

// selinuxMode reads the kernel's own answer: /sys/fs/selinux/enforce holds 1
// when SELinux enforces and 0 when it only logs; without the file the kernel
// runs without SELinux.
func selinuxMode() string {
	content, err := os.ReadFile("/sys/fs/selinux/enforce")
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "SELinux off"
	case err != nil:
		return "SELinux not read: " + err.Error()
	case strings.TrimSpace(string(content)) == "1":
		return "SELinux enforcing"
	default:
		return "SELinux permissive"
	}
}
