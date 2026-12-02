// The system journal, as the inference node reads it: the kernel's lines of
// the boot that ended (the cause of a restart), the lines of an inference
// node process that died, and the out-of-memory killer's lines that name a
// replica's processes. Two machine facts decide whether the node can read
// them, and the install sets both:
//
//   - The node's service account reads the system journal as a member of the
//     systemd-journal group, which the node's unit names
//     (SupplementaryGroups=). systemd refuses to start a unit that names a
//     group the machine does not have, so the line is written only where the
//     group exists, and the install says what is lost where it does not.
//   - The journal is kept across restarts of the machine only where journald
//     stores it on disk. Many distributions keep it in memory by default
//     (Storage=auto without /var/log/journal), so the previous boot's lines
//     are gone at the start that needs them. The install sets
//     Storage=persistent in a drop-in of its own, unless the operator chose
//     a storage mode explicitly, which is kept.

package installer

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hostlog"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
)

const (
	// journaldConfigFile is the machine's own journald configuration, and
	// journaldDropInDirectory the directory of the drop-ins that override it.
	journaldConfigFile      = "/etc/systemd/journald.conf"
	journaldDropInDirectory = "/etc/systemd/journald.conf.d"
	// persistentJournalDirectory is where journald keeps the journal on disk.
	persistentJournalDirectory = "/var/log/journal"
	// getentKeyNotFound is getent's own exit status for "no such entry": the
	// genuine negative of the group probe.
	getentKeyNotFound = 2
)

// journaldDropIn is the drop-in's content.
const journaldDropIn = `# Written by the onprem.ai inference node installer; the uninstall removes it.
# Keeps the system journal across restarts of this machine, so the inference
# node can read the kernel's lines of the boot before a restart (the cause of
# an out-of-memory panic) and the log lines of a node process that died.
[Journal]
Storage=persistent
`

// journalGroupAnswer is whether the journal group exists on this machine,
// and when it does not, or cannot be told, why.
type journalGroupAnswer struct {
	present bool
	reason  string
}

// journalGroup asks the machine's own group database whether the journal
// group exists. getent's "no such entry" is the genuine negative; any other
// failure is not, and its reason is kept, because the line is left out then
// too and the operator reads why.
func (i *Installer) journalGroup(ctx context.Context) journalGroupAnswer {
	output, err := i.run(ctx, "getent", "group", hostlog.JournalReadGroup)
	if err == nil {
		return journalGroupAnswer{present: true}
	}
	var exitError *exec.ExitError
	if (errors.As(err, &exitError) && exitError.ExitCode() == getentKeyNotFound) || err.Error() == "exit status 2" {
		return journalGroupAnswer{reason: fmt.Sprintf("this machine has no %s group", hostlog.JournalReadGroup)}
	}
	return journalGroupAnswer{reason: fmt.Sprintf("'getent group %s' did not answer whether the group exists: %s",
		hostlog.JournalReadGroup, commandReason(output, err))}
}

// sayJournalGroupMissing tells the operator what the node cannot read when
// its unit names no journal group.
func (i *Installer) sayJournalGroupMissing(answer journalGroupAnswer) {
	if answer.present {
		return
	}
	i.say("%s", operatormessage.Message{
		What: "Warning: the inference node will not read the system journal.",
		Cause: []string{
			answer.reason,
			"Its error reports will say that the kernel's lines of a restart, the lines of a node process that",
			"stopped, and the out-of-memory lines of a replica could not be read.",
		},
		Fix: hostlog.JournalAccessFix(true),
	}.String())
}

// supplementaryGroupsLine is the node unit's line that lets the service
// account read the system journal, or nothing where the group is missing.
func supplementaryGroupsLine(answer journalGroupAnswer) string {
	if !answer.present {
		return ""
	}
	return "# The system journal: the kernel's lines of the boot before a restart, the\n" +
		"# lines of a node process that stopped, the out-of-memory killer's lines.\n" +
		"SupplementaryGroups=" + hostlog.JournalReadGroup + "\n"
}

// KeepJournalAcrossRestarts makes journald store the system journal on disk,
// so the previous boot's lines survive a restart of the machine. It writes
// the drop-in, has journald read it (a restart of journald), gives the
// journal directory the group and permissions systemd's own rule names, and
// moves what journald holds in memory to disk. A machine where the drop-in is
// already in place is changed nothing. A storage mode the operator set
// explicitly in /etc is the operator's: it is kept, and the run says what it
// costs. A failed step returns its complete reason; the node works without a
// kept journal, so the caller reports it as a warning.
func (i *Installer) KeepJournalAcrossRestarts(ctx context.Context) error {
	if i.layout.OS != "linux" || i.layout.JournaldDropInFile == "" {
		return nil
	}
	storage, setIn, err := i.operatorJournalStorage()
	if err != nil {
		return err
	}
	if storage != "" && storage != "auto" && storage != "persistent" {
		i.say("Warning: kept Storage=%s in %s, the journal storage this machine's administrator chose. The system "+
			"journal is then not kept across restarts of this machine, and the inference node's error report after "+
			"a restart cannot name its cause from the kernel's lines.", storage, setIn)
		return nil
	}
	path := i.path(i.layout.JournaldDropInFile)
	if existing, err := os.ReadFile(path); err == nil && string(existing) == journaldDropIn { //nolint:gosec // our own drop-in, named by the layout
		return nil
	}
	if err := writeFile(path, []byte(journaldDropIn), 0o644); err != nil {
		return defect("journal-not-kept", "the system journal is not kept across restarts of this machine: %v", err)
	}
	i.say("Keeping the system journal across restarts of this machine (%s, Storage=persistent), so an error report "+
		"after a restart can name its cause", i.layout.JournaldDropInFile)
	steps := [][]string{
		{"systemctl", "restart", "systemd-journald.service"},
		{"systemd-tmpfiles", "--create", "--prefix", persistentJournalDirectory},
		{"journalctl", "--flush"},
	}
	for _, step := range steps {
		if output, err := i.run(ctx, step[0], step[1:]...); err != nil {
			return defect("journal-not-kept",
				"%s is written, but '%s' failed: %s. The system journal is kept on disk from the next restart of this machine",
				i.layout.JournaldDropInFile, strings.Join(step, " "), commandReason(output, err))
		}
	}
	return nil
}

// operatorJournalStorage is the Storage= the machine's administrator set in
// /etc: journald.conf, then its drop-ins in name order, the last one winning
// as journald reads them. Our own drop-in is not the operator's and is left
// out. Empty when none sets it. A file that exists and cannot be read is a
// failure with its reason, never read as "not set".
func (i *Installer) operatorJournalStorage() (storage, setIn string, err error) {
	files := []string{journaldConfigFile}
	entries, readErr := os.ReadDir(i.path(journaldDropInDirectory))
	if readErr != nil && !errors.Is(readErr, fs.ErrNotExist) {
		return "", "", defect("journal-not-kept", "could not read %s to learn the journal storage this machine's administrator chose: %v",
			journaldDropInDirectory, readErr)
	}
	names := []string{}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".conf") {
			names = append(names, entry.Name())
		}
	}
	slices.Sort(names)
	for _, name := range names {
		file := filepath.Join(journaldDropInDirectory, name)
		if file != i.layout.JournaldDropInFile {
			files = append(files, file)
		}
	}
	for _, file := range files {
		value, found, err := journalStorageSetting(i.path(file))
		if err != nil {
			return "", "", defect("journal-not-kept", "could not read %s to learn the journal storage this machine's administrator chose: %v", file, err)
		}
		if found {
			storage, setIn = value, file
		}
	}
	return storage, setIn, nil
}

// journalStorageSetting is the Storage= value of one journald file's
// [Journal] section; found is false when the file or the setting is absent.
func journalStorageSetting(path string) (value string, found bool, err error) {
	file, err := os.Open(path) //nolint:gosec // a journald configuration file under /etc, named by this file
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	defer func() { _ = file.Close() }()
	section := ""
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";"):
			continue
		case strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]"):
			section = line
		case section == "[Journal]":
			if key, setting, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == "Storage" {
				value, found = strings.ToLower(strings.TrimSpace(setting)), true
			}
		}
	}
	return value, found, scanner.Err()
}
