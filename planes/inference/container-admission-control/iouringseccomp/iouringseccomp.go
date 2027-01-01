// Package iouringseccomp holds the seccomp filters a replica container may
// run under instead of the container engine's default: the default with the
// three io_uring system calls allowed beside it, and nothing else opened.
//
// The container engines removed these calls from their default filters in
// 2023, because kernel defects in io_uring had been used to leave a container
// (moby/moby pull request 46762). An engine that reads large tables from disk
// with io_uring cannot start without them. Switching the filter off
// ("seccomp=unconfined") would open every other call the default refuses as
// well, so a deploy profile ships one of these files instead and names it in
// its compose file, as Compose does:
//
//	security_opt:
//	  - seccomp=./container-files/seccomp-io-uring.json
//
// A filter is a file a profile's author could change, so it is admitted only
// when it is one of the files in filters/, byte for byte. Two programs read
// these files, so they can never disagree about them: the lifecycle manager
// checks the profile's file against them and sends it with the container it
// creates, and the container admission control forwards a security option
// only when it carries one of them. Standard library only, as the admission
// control is.
package iouringseccomp

import (
	"embed"
	"io/fs"
	"slices"
	"strings"
)

// dockerDefault is Docker's default seccomp filter, byte for byte:
// seccomp/default.json of github.com/moby/profiles at the tag seccomp/v0.3.0
// (Apache License 2.0), the version Docker Engine 29.10 runs containers with.
// No container runs under it from here; the tests show with it that every
// file in filters/ is this default and one more rule.
//
//go:embed docker-default.json
var dockerDefault []byte

// filterFiles are the filters a profile may ship. Each is one release of
// Docker's default filter with the rule that allows SystemCalls appended, and
// is named after that release. A newer default filter is added as a new file;
// the older ones stay, so a profile written against one keeps deploying.
//
//go:embed filters/*.json
var filterFiles embed.FS

// SystemCalls are the calls a filter allows beside Docker's default.
var SystemCalls = []string{"io_uring_enter", "io_uring_register", "io_uring_setup"}

// securityOptionPrefix is how a Docker Engine API create request names a
// seccomp filter in HostConfig.SecurityOpt: the filter's JSON follows it.
const securityOptionPrefix = "seccomp="

// admittedFilter is one file of filters/: its name there and its content.
type admittedFilter struct {
	fileName string
	content  string
}

// filters is every admitted filter.
var filters = readFilters()

func readFilters() []admittedFilter {
	entries, err := fs.ReadDir(filterFiles, "filters")
	if err != nil {
		panic("the embedded seccomp filters cannot be listed: " + err.Error())
	}
	read := make([]admittedFilter, 0, len(entries))
	for _, entry := range entries {
		content, err := fs.ReadFile(filterFiles, "filters/"+entry.Name())
		if err != nil {
			panic("the embedded seccomp filter " + entry.Name() + " cannot be read: " + err.Error())
		}
		read = append(read, admittedFilter{fileName: entry.Name(), content: string(content)})
	}
	return read
}

// AdmittedFilters is every filter a profile may ship, each as the content of
// its file.
func AdmittedFilters() [][]byte {
	contents := make([][]byte, 0, len(filters))
	for _, filter := range filters {
		contents = append(contents, []byte(filter.content))
	}
	return contents
}

// IsAdmittedFilter tells whether a seccomp filter file is one a replica
// container may run under: one of the files in filters/, byte for byte.
func IsAdmittedFilter(content []byte) bool {
	return slices.ContainsFunc(filters, func(filter admittedFilter) bool { return filter.content == string(content) })
}

// SecurityOption is the HostConfig.SecurityOpt entry that runs a container
// under the filter.
func SecurityOption(filter []byte) string {
	return securityOptionPrefix + string(filter)
}

// AdmitsSecurityOption tells whether a HostConfig.SecurityOpt entry is an
// admitted filter and nothing else. It compares text, so "seccomp=unconfined",
// a label or apparmor option, and an admitted filter with one more call in it
// are all refused.
func AdmitsSecurityOption(option string) bool {
	_, _, admitted := FilterOfSecurityOption(option)
	return admitted
}

// FilterOfSecurityOption answers the admitted filter a HostConfig.SecurityOpt
// entry carries: the name of its file in filters/ and its content. Podman
// reads a filter only as a file, so the container admission control writes
// the content under that name and sends the file's path
// (SecurityOptionOfFile).
func FilterOfSecurityOption(option string) (fileName string, content []byte, admitted bool) {
	text, isSeccomp := strings.CutPrefix(option, securityOptionPrefix)
	if !isSeccomp {
		return "", nil, false
	}
	for _, filter := range filters {
		if filter.content == text {
			return filter.fileName, []byte(filter.content), true
		}
	}
	return "", nil, false
}

// SecurityOptionOfFile is the HostConfig.SecurityOpt entry that runs a
// container under the filter in the file at path: the form Podman reads.
func SecurityOptionOfFile(path string) string {
	return securityOptionPrefix + path
}
