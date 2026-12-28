//go:build linux

// Command directory-preparation prepares directories for programs that run
// without root: it creates each one that is missing and sets its owner, its
// mode and, on a machine with SELinux, its label type. It runs as root and
// exits. Its -policy flag names which of its policies it runs, the way
// container-admission-control's does; it has no default.
//
// Under the control-plane policy, the release's compose file runs it as a
// one-shot container at every start of the control plane, before the services
// that use the directories, with the list the release ships; no install or
// update path can skip it. Under the inference-node policy, a systemd unit
// runs it as root when the inference node's service account writes a request
// to prepare its model weights directory, and another runs it before every
// start of the inference node for the directories the node's containers read,
// with the paths the unit names.
package main

import (
	"context"
	"flag"
	"fmt"
	"github.com/onprem-ai/platform/planes/inference/container-admission-control/selinuxrules"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/container-admission-control/readergroup"
	directorypreparation "github.com/onprem-ai/platform/planes/inference/directory-preparation"
)

// The policies, by the names the -policy flag takes.
const (
	policyControlPlane  = "control-plane"
	policyInferenceNode = "inference-node"
)

// The policies as -help and the refusals name them.
const policiesNamed = policyControlPlane + " (the list a release ships, at every start of the control plane) or " +
	policyInferenceNode + " (the one directory an inference node's request names, as its model weights directory, " +
	"or the directories its containers read, before every start of the inference node)"

// containerDirectoryMode is the mode of a directory the inference node's
// containers read: the service account's, readable by the reader group, and
// setgid so what the node writes there later carries the group (2750).
const containerDirectoryMode = directorypreparation.ReaderGroupDirectoryMode

// containerDirectoryLabel is the SELinux type a container may read.
const containerDirectoryLabel = selinuxrules.ContainerLabelType

// The exit codes. -check tells a difference (1) from a run that could not
// check at all (2), so a caller never reads "could not look" as "differs".
const (
	exitPrepared   = 0
	exitDiffers    = 1
	exitNotChecked = 2
	exitFailed     = 1
	exitUsage      = 2
)

const usage = `directory-preparation -policy control-plane -list FILE -area DIRECTORY [-check]
directory-preparation -policy inference-node -request FILE -result FILE -owner USER
directory-preparation -policy inference-node -area DIRECTORY -owner USER -container-directory PATH [-container-directory PATH ...]

Prepares directories for programs that run without root, and exits. It runs as
root. -policy is required and has no default.

-policy control-plane
  Prepares every directory the list FILE names, inside DIRECTORY only: it
  creates a missing directory (its missing parents as root's, 0755), then sets
  the directory's owner, group and mode and, when SELinux labels DIRECTORY, its
  type. A list with a mistake is refused whole, with every mistake named, and
  nothing is changed.

-policy inference-node
  Prepares the one directory the request FILE names as the inference node's
  model weights directory, and writes the answer (prepared, refused or failed,
  with the reason) to the result FILE. It creates the group onprem-ai-readers
  when the machine has none, then creates the directory (its missing parents
  as root's, 0755) and gives it to USER and the group onprem-ai-readers, mode
  2750. Of an existing directory it takes one USER owns already, whatever it
  holds (its group and mode are set, and what USER owns inside is shared with
  the group as below), and one that is empty, owned by root and the top of a
  mounted disk. Where SELinux is enabled, it records a permanent rule that
  labels the directory container_file_t and applies it to the directory
  itself; no rule is ever deleted. It refuses a relative path, a system
  directory or a path inside one (/, /etc, /usr, /var/lib/docker,
  /var/lib/containers, ...), the top directories /home, /mnt, /opt, /srv and
  /var themselves, a new directory in this product's own root trees
  (/var/lib/onprem-ai, /var/cache/onprem-ai, /opt/onprem-ai) outside the
  inference node's data directory, a symbolic link anywhere on the path, a path through a directory
  another account owns, a file, and every other existing directory: another
  account's, and one root owns that is not empty or not the top of a mounted
  disk (root services read such directories). The request names a path and
  nothing else; the owner is USER, from the unit. It exits 0 when it wrote an
  answer, whatever the answer, and 1 when it could not.

-policy inference-node -area DIRECTORY -owner USER -container-directory PATH ...
  Prepares the directories the inference node's containers read. A root unit
  runs it before every start of the inference node, and that unit names the
  paths. Each PATH must be a clean absolute path inside DIRECTORY (the node's
  data directory); one that is not refuses the whole run, and nothing is
  changed. It creates the group onprem-ai-readers when the machine has none.
  For each PATH it creates the directory when it is missing (its missing
  parents as root's, 0755), then sets the directory itself to USER (an
  account name) and the group onprem-ai-readers, mode 2750, and, when
  DIRECTORY carries an SELinux label, the type container_file_t. Inside the
  directory it shares what USER owns with the group: each directory gets the
  group, group read and traverse and setgid; each regular file the group and
  group read (group execute too where USER may execute it). The group never
  gets write, others never get a bit, USER's bits stay, and the directory
  .env-files (each replica's secrets) is never entered. Owners and labels
  inside stay, and a file the node writes there later inherits the group
  (setgid) and the directory's type. A run on directories that are already
  prepared changes nothing. It exits 0 when every directory is prepared and 1
  when one could not be; it stops at the first that could not be.

  The group onprem-ai-readers has no members. The inference node adds it to
  each container it starts, so a container reads these files whatever user
  its image runs as; they are never readable by every user, because model
  weights can be licensed or private.

What it never does, under either policy:
  - delete, move or empty anything;
  - follow a symbolic link: a link anywhere on a path is refused;
  - act outside DIRECTORY (control-plane, and inference-node with
    -container-directory) or outside the one path the request names
    (inference-node with -request): a path outside it, or one with "..", is
    refused;
  - change the label of anything inside a directory, or the mode of anything
    inside one but the group's bits the inference-node policy shares.
A file where a directory is expected is refused, not replaced.

Each line of the list FILE (control-plane) is one directory (# starts a comment):
  <path> <owner>:<group> <mode> [<selinux-type>] [contents]
  /prepared/trusted-certificate-authorities 1000:1000 0755 container_file_t
Owner and group are numeric ids; mode is four octal digits. contents gives
everything inside the directory the owner too (never through a link, never
across a mount); modes and labels inside stay. The owners it replaces are not
recorded anywhere.

It is idempotent: a directory that is already right is left as it is.

-check changes nothing. It exits 0 when every directory is prepared, 1 when a
directory is missing or differs (each one named), and 2 when it could not check.
Without -check it exits 0 when every directory is prepared, 1 when one could not
be, and 2 for a usage mistake.

Flags:
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(arguments []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("directory-preparation", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprint(stderr, usage)
		flags.PrintDefaults()
	}
	policy := flags.String("policy", "", "required, no default: the policy this program runs, "+policiesNamed)
	listFile := flags.String("list", "", "control-plane policy, required: the directory preparation list")
	areaRoot := flags.String("area", "", "control-plane policy, required: the one directory every entry must be inside; it is never changed itself")
	check := flags.Bool("check", false, "control-plane policy: change nothing; report each directory that is missing or differs, and exit 1 when one does")
	requestFile := flags.String("request", "", "inference-node policy, required: the request the inference node's service account wrote")
	resultFile := flags.String("result", "", "inference-node policy, required: where the answer is written")
	ownerName := flags.String("owner", "", "inference-node policy, required: the inference node's service account, which the directory is given to")
	var containerDirectories pathList
	flags.Var(&containerDirectories, "container-directory",
		"inference-node policy, repeatable: a directory the inference node's containers read, inside -area; "+
			"it is given to -owner and the group "+readergroup.Name+" (2750), what -owner keeps inside is shared with the group, "+
			"and it gets the SELinux type "+containerDirectoryLabel)
	if err := flags.Parse(arguments); err != nil {
		return exitUsage
	}
	if err := checkPolicy(*policy); err != nil {
		_, _ = fmt.Fprintf(stderr, "directory-preparation: %v\n", err)
		return exitUsage
	}
	if *policy == policyInferenceNode {
		if len(containerDirectories) > 0 {
			if *areaRoot == "" || *ownerName == "" || *requestFile != "" || *resultFile != "" || *listFile != "" || *check || flags.NArg() > 0 {
				flags.Usage()
				return exitUsage
			}
			return runInferenceNodeContainerDirectories(*areaRoot, *ownerName, containerDirectories,
				directorypreparation.MachineSELinux{AreaRoot: *areaRoot}, directorypreparation.EnsureReaderGroup, stdout, stderr)
		}
		if *requestFile == "" || *resultFile == "" || *ownerName == "" || *listFile != "" || *areaRoot != "" || *check || flags.NArg() > 0 {
			flags.Usage()
			return exitUsage
		}
		return runInferenceNode(*requestFile, *resultFile, *ownerName, directorypreparation.EnsureReaderGroup, stdout, stderr)
	}
	if *requestFile != "" || *resultFile != "" || *ownerName != "" || len(containerDirectories) > 0 {
		flags.Usage()
		return exitUsage
	}
	if *listFile == "" || *areaRoot == "" || flags.NArg() > 0 {
		flags.Usage()
		return exitUsage
	}
	if *check {
		return runCheck(*listFile, *areaRoot, stdout, stderr)
	}
	return runApply(*listFile, *areaRoot, stdout, stderr)
}

// checkPolicy refuses a start without a policy, or with one this program does
// not have, and names the policies that exist.
func checkPolicy(policy string) error {
	switch policy {
	case policyControlPlane, policyInferenceNode:
		return nil
	case "":
		return fmt.Errorf("-policy is required and has no default: name %s", policiesNamed)
	default:
		return fmt.Errorf("the policy %q does not exist: the policies are %s", policy, policiesNamed)
	}
}

func readEntries(listFile string) ([]directorypreparation.Entry, error) {
	content, err := os.ReadFile(listFile)
	if err != nil {
		return nil, fmt.Errorf("could not read the list %s: %w", listFile, err)
	}
	entries, err := directorypreparation.ParseList(content)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", listFile, err)
	}
	return entries, nil
}

func runCheck(listFile, areaRoot string, stdout, stderr io.Writer) int {
	entries, err := readEntries(listFile)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "directory-preparation: %v\n", err)
		return exitNotChecked
	}
	area := directorypreparation.Area{Root: areaRoot}
	selinux := directorypreparation.MachineSELinux{AreaRoot: areaRoot}
	differences, err := directorypreparation.Check(entries, area, selinux)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "directory-preparation: %v\n", err)
		return exitNotChecked
	}
	for _, difference := range differences {
		_, _ = fmt.Fprintf(stdout, "%s: %s\n", difference.Path, strings.Join(difference.Changed, ", "))
	}
	if len(differences) > 0 {
		return exitDiffers
	}
	_, _ = fmt.Fprintf(stdout, "all %d directories are prepared\n", len(entries))
	return exitPrepared
}

func runApply(listFile, areaRoot string, stdout, stderr io.Writer) int {
	entries, err := readEntries(listFile)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "directory-preparation: %v\n", err)
		return exitFailed
	}
	area := directorypreparation.Area{Root: areaRoot}
	selinux := directorypreparation.MachineSELinux{AreaRoot: areaRoot}
	changes, err := directorypreparation.Apply(entries, area, selinux)
	for _, change := range changes {
		report(stdout, change)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "directory-preparation: %v\n", err)
		return exitFailed
	}
	_, _ = fmt.Fprintf(stdout, "prepared %d directories\n", len(entries))
	return exitPrepared
}

func report(out io.Writer, change directorypreparation.Change) {
	switch {
	case change.Created:
		_, _ = fmt.Fprintf(out, "%s: created (%s)\n", change.Path, strings.Join(change.Changed, ", "))
	case len(change.Changed) > 0:
		_, _ = fmt.Fprintf(out, "%s: set %s\n", change.Path, strings.Join(change.Changed, ", "))
	default:
		_, _ = fmt.Fprintf(out, "%s: already prepared\n", change.Path)
	}
}

// runInferenceNode answers one request. Every outcome the request can have is
// an answer in the result file; only a run that could not write one exits 1,
// and the waiting inference node then times out and says so.
func runInferenceNode(requestFile, resultFile, ownerName string, readerGroup ensureReaderGroup, stdout, stderr io.Writer) int {
	owner, err := lookupOwner(ownerName)
	if err != nil {
		return answer(resultFile, directorypreparation.CachedFileSetDirectoryResult{
			Outcome: directorypreparation.OutcomeFailed,
			Message: "Could not prepare the model weights directory.\nCause: " + err.Error() +
				"\nFix:\n  1. This is a defect, not a setting. Send the error report to support.",
		}, stdout, stderr)
	}
	request, err := directorypreparation.ReadCachedFileSetDirectoryRequest(requestFile)
	if err != nil {
		return answerFor(resultFile, directorypreparation.CachedFileSetDirectoryResult{
			Outcome: directorypreparation.OutcomeFailed,
			Message: "Could not prepare the model weights directory.\nCause: " + err.Error() +
				"\nFix:\n  1. This is a defect, not a setting. Send the error report to support.",
		}, owner.GID, stdout, stderr)
	}
	readerGroupID, _, err := readerGroup(context.Background())
	if err != nil {
		return answerFor(resultFile, directorypreparation.CachedFileSetDirectoryResult{
			RequestID:              request.RequestID,
			CachedFileSetDirectory: request.CachedFileSetDirectory,
			Outcome:                directorypreparation.OutcomeFailed,
			Message: fmt.Sprintf("Could not prepare %s as the model weights directory.\nCause: %v", request.CachedFileSetDirectory, err) +
				"\nFix:\n  1. This is a defect, not a setting. Send the error report to support.",
		}, owner.GID, stdout, stderr)
	}
	result := directorypreparation.PrepareCachedFileSetDirectory(context.Background(), request, owner, readerGroupID, directorypreparation.MachineFileContextRules{})
	return answerFor(resultFile, result, owner.GID, stdout, stderr)
}

// ensureReaderGroup creates the reader group when the machine has none and
// answers its id, and whether it created it (directorypreparation.EnsureReaderGroup;
// the tests give a group the test account may hand files to).
type ensureReaderGroup func(context.Context) (int, bool, error)

// runInferenceNodeContainerDirectories prepares the directories the inference
// node's containers read, before the node starts: the reader group exists,
// each directory is USER's and the reader group's, 2750, what USER keeps
// inside is shared with the group, and each carries the label containers may
// read where SELinux labels the area. The paths come from the unit root
// wrote, never from the node, and each must be inside the area: one that is
// not refuses the whole run before anything is changed, the group included.
// No link is ever followed.
func runInferenceNodeContainerDirectories(areaRoot, ownerName string, directories []string,
	selinux directorypreparation.SELinux, readerGroup ensureReaderGroup, stdout, stderr io.Writer) int {
	owner, err := lookupOwner(ownerName)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "directory-preparation: %v\n", err)
		return exitFailed
	}
	area := directorypreparation.Area{Root: areaRoot}
	for _, directory := range directories {
		// The same check the list makes: Area.Contains compares path
		// components, so a path with ".." in it would pass as inside.
		if !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
			_, _ = fmt.Fprintf(stderr, "directory-preparation: refused, and nothing was changed: %q is not a clean absolute path\n", directory)
			return exitFailed
		}
		if !area.Contains(directory) {
			_, _ = fmt.Fprintf(stderr, "directory-preparation: refused, and nothing was changed: %s is outside %s, the only area this program may prepare\n",
				directory, areaRoot)
			return exitFailed
		}
	}
	readerGroupID, created, err := readerGroup(context.Background())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "directory-preparation: %v\n", err)
		return exitFailed
	}
	if created {
		_, _ = fmt.Fprintf(stdout, "created the group %s (%d)\n", readergroup.Name, readerGroupID)
	}
	entries := make([]directorypreparation.Entry, 0, len(directories))
	for _, directory := range directories {
		entries = append(entries, directorypreparation.Entry{
			Path: directory, Owner: owner.UID, Group: readerGroupID,
			Mode: containerDirectoryMode, SELinuxType: containerDirectoryLabel,
			GroupReadableContents: true,
		})
	}
	changes, err := directorypreparation.Apply(entries, area, selinux)
	for _, change := range changes {
		report(stdout, change)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "directory-preparation: %v\n", err)
		return exitFailed
	}
	_, _ = fmt.Fprintf(stdout, "prepared %d directories\n", len(entries))
	return exitPrepared
}

// pathList is a flag that may be given more than once; each value is one path.
type pathList []string

func (l *pathList) String() string { return strings.Join(*l, ",") }

func (l *pathList) Set(value string) error {
	*l = append(*l, value)
	return nil
}

// answer writes an answer that could be given before the account was read;
// answerFor hands it to the account's group, so the inference node can read it.
func answer(resultFile string, result directorypreparation.CachedFileSetDirectoryResult, stdout, stderr io.Writer) int {
	return answerFor(resultFile, result, -1, stdout, stderr)
}

func answerFor(resultFile string, result directorypreparation.CachedFileSetDirectoryResult, groupID int, stdout, stderr io.Writer) int {
	if err := directorypreparation.WriteCachedFileSetDirectoryResult(resultFile, result, groupID); err != nil {
		_, _ = fmt.Fprintf(stderr, "directory-preparation: %v; the answer was: %s %s\n", err, result.Outcome, result.Message)
		return exitFailed
	}
	_, _ = fmt.Fprintf(stdout, "%s: %s\n", result.Outcome, result.Message)
	return exitPrepared
}

// lookupOwner reads the service account the unit names, by its name.
func lookupOwner(name string) (directorypreparation.Owner, error) {
	account, err := user.Lookup(name)
	if err != nil {
		return directorypreparation.Owner{}, fmt.Errorf("the account %s the unit names does not exist on this machine: %w", name, err)
	}
	uid, uidErr := strconv.Atoi(account.Uid)
	gid, gidErr := strconv.Atoi(account.Gid)
	if uidErr != nil || gidErr != nil {
		return directorypreparation.Owner{}, fmt.Errorf("the account %s has the ids %q:%q, which are not numbers", name, account.Uid, account.Gid)
	}
	if uid == 0 {
		return directorypreparation.Owner{}, fmt.Errorf("the account %s is root; the model weights directory belongs to the inference node's service account", name)
	}
	return directorypreparation.Owner{UID: uid, GID: gid, Name: name}, nil
}
