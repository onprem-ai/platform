// Package directorypreparation prepares directories for services that run
// without root: it creates each directory a list names, and sets its owner, its
// mode and, where SELinux confines containers, its label. It never deletes,
// moves or empties anything, and never follows a symbolic link. What is inside
// a directory it changes only where an entry asks for it: the owner of a
// service's data volume (contents), and the group read of what the inference
// node's containers read (GroupReadableContents).
//
// The list is a file, so the same program serves two callers. On the control
// plane's machine the release ships the list and a one-shot container applies
// it at every start, before the services that need the directories. On an
// inference node a request file names the one directory an operator chose
// (issue #290). Each caller fixes the area the program may act in; a path
// outside it is refused before anything is changed.
package directorypreparation

import (
	"bufio"
	"bytes"
	"fmt"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
)

// Entry is one directory of the list.
type Entry struct {
	// Path is absolute and clean, inside the allowed area.
	Path string
	// Owner and Group are numeric ids: a name would resolve differently in
	// every container and on every machine.
	Owner int
	Group int
	// Mode is the directory's permission bits, with fs.ModeSetgid for a
	// directory that hands its group down (a list names 0000 to 0777 only).
	Mode fs.FileMode
	// SELinuxType is the label type the directory gets on a machine whose
	// SELinux is enabled, for example container_file_t; empty sets no label.
	SELinuxType string
	// OwnContents gives everything inside the directory the same owner and
	// group too (the `contents` option): for a service's data volume that an
	// earlier release wrote as another user. Links are never followed; their
	// own owner is set, never their target's. Modes and labels inside are left
	// as they are.
	OwnContents bool
	// GroupReadableContents shares everything inside the directory that its
	// owner owns with the entry's group: group read (and traverse and setgid
	// for a directory), never write, never a bit for others (the inference
	// node policy's container directories, with the reader group). Links are
	// never followed, other file systems never entered, and
	// EnvFilesDirectoryName never shared. A list never sets it.
	GroupReadableContents bool
}

// maximumID is the highest uid or gid an entry may name: 2^31-1, the
// largest id every Linux tool handles.
const maximumID = 1<<31 - 1

// ParseList reads a directory preparation list. One entry per line:
//
//	<path> <owner>:<group> <mode> [<selinux-type>] [contents]
//
// for example `/prepared/trusted-certificate-authorities 1000:1000 0755
// container_file_t`, or `/prepared/volumes/object-storage-data 1000:1000 0700 contents`
// to give what is inside the owner too. Blank lines and lines starting with # are ignored. Every
// mistake is named with its line number; nothing is applied from a list that
// has one.
func ParseList(content []byte) ([]Entry, error) {
	var entries []Entry
	var problems []string
	seen := map[string]int{}
	scanner := bufio.NewScanner(bytes.NewReader(content))
	number := 0
	for scanner.Scan() {
		number++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		entry, err := parseLine(line)
		if err != nil {
			problems = append(problems, fmt.Sprintf("line %d: %v", number, err))
			continue
		}
		if first, ok := seen[entry.Path]; ok {
			problems = append(problems, fmt.Sprintf("line %d: %s is already on line %d", number, entry.Path, first))
			continue
		}
		seen[entry.Path] = number
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("could not read the directory preparation list: %w", err)
	}
	if len(problems) > 0 {
		return nil, fmt.Errorf("the directory preparation list has %d mistake(s), and nothing was changed: %s",
			len(problems), strings.Join(problems, "; "))
	}
	return entries, nil
}

func parseLine(line string) (Entry, error) {
	fields := strings.Fields(line)
	const shape = "<path> <owner>:<group> <mode> [<selinux-type>] [contents]"
	if len(fields) < 3 || len(fields) > 5 {
		return Entry{}, fmt.Errorf("%q has %d fields; an entry is %s", line, len(fields), shape)
	}
	path := fields[0]
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || path == "/" {
		return Entry{}, fmt.Errorf("%q is not an absolute, clean path other than /", path)
	}
	ownerText, groupText, found := strings.Cut(fields[1], ":")
	if !found {
		return Entry{}, fmt.Errorf("%q is not <owner>:<group> with numeric ids", fields[1])
	}
	owner, err := parseID(ownerText)
	if err != nil {
		return Entry{}, fmt.Errorf("the owner %q: %w", ownerText, err)
	}
	group, err := parseID(groupText)
	if err != nil {
		return Entry{}, fmt.Errorf("the group %q: %w", groupText, err)
	}
	mode, err := strconv.ParseUint(fields[2], 8, 32)
	if err != nil || len(fields[2]) != 4 || !strings.HasPrefix(fields[2], "0") || mode&^0o777 != 0 {
		return Entry{}, fmt.Errorf("the mode %q is not four octal digits from 0000 to 0777", fields[2])
	}
	entry := Entry{Path: path, Owner: owner, Group: group, Mode: fs.FileMode(mode)}
	for index, option := range fields[3:] {
		switch {
		case option == "contents":
			if entry.OwnContents {
				return Entry{}, fmt.Errorf("contents is named twice")
			}
			entry.OwnContents = true
		case index == 0 && validSELinuxType(option):
			entry.SELinuxType = option
		default:
			return Entry{}, fmt.Errorf("%q is neither an SELinux type such as container_file_t (right after the mode) nor contents; an entry is %s", option, shape)
		}
	}
	return entry, nil
}

func parseID(text string) (int, error) {
	id, err := strconv.Atoi(text)
	if err != nil || id < 0 || id > maximumID || strconv.Itoa(id) != text {
		return 0, fmt.Errorf("is not a number from 0 to %d", maximumID)
	}
	return id, nil
}

// validSELinuxType accepts a type name: lowercase letters, digits and
// underscores, ending in _t, as every SELinux type is spelled.
func validSELinuxType(name string) bool {
	if !strings.HasSuffix(name, "_t") || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}
