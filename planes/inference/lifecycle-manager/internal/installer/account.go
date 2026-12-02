package installer

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// EnsureServiceAccount creates the unprivileged service account, or
// completes an incomplete one. One account, no login, and deliberately
// never a member of the docker group.
func (i *Installer) EnsureServiceAccount(ctx context.Context) error {
	switch i.layout.OS {
	case "linux":
		return i.ensureLinuxAccount(ctx)
	case "darwin":
		return i.ensureMacOSAccount(ctx)
	default:
		return defect("unsupported-operating-system", "no service-account recipe exists for %s", i.layout.OS)
	}
}

// ensureLinuxAccount creates the group explicitly and names it in useradd,
// so the account never depends on the distribution's USERGROUPS_ENAB
// default (install-compatibility.md, entry 6), then verifies both resolve.
func (i *Installer) ensureLinuxAccount(ctx context.Context) error {
	group, account := i.layout.ServiceGroup, i.layout.ServiceAccount
	if _, err := i.run(ctx, "getent", "group", group); err != nil {
		if output, err := i.run(ctx, "groupadd", "--system", group); err != nil {
			return defect("service-group-create-failed", "creating the %s service group failed: %s", group, commandReason(output, err))
		}
	}
	if _, err := i.run(ctx, "id", "-u", account); err != nil {
		if output, err := i.run(ctx, "useradd", "--system", "--home-dir", i.layout.StateRoot,
			"--shell", "/usr/sbin/nologin", "--gid", group, account); err != nil {
			return defect("service-account-create-failed", "creating the %s service account failed: %s", account, commandReason(output, err))
		}
	}
	if output, err := i.run(ctx, "id", "-u", account); err != nil {
		return defect("service-account-unresolvable",
			"the %s service account was created but does not resolve as a user (%s): the account database and the name service disagree.",
			account, commandReason(output, err))
	}
	if _, err := i.run(ctx, "getent", "group", group); err != nil {
		return defect("service-group-unresolvable", "the %s service group was created but does not resolve as a group.", group)
	}
	return i.ensureReaderGroup(ctx)
}

// ensureReaderGroup creates the reader group (Layout.ReaderGroup): a system
// group nobody is a member of, which the inference node adds to its
// containers so they read the files it mounts. directory-preparation creates
// it too, before every start of the inference node, so a machine updated from
// a release before the group has it as well.
func (i *Installer) ensureReaderGroup(ctx context.Context) error {
	group := i.layout.ReaderGroup
	if group == "" {
		return nil
	}
	if _, err := i.run(ctx, "getent", "group", group); err == nil {
		return nil
	}
	if output, err := i.run(ctx, "groupadd", "--system", group); err != nil {
		return defect("reader-group-create-failed", "creating the %s group failed: %s", group, commandReason(output, err))
	}
	if _, err := i.run(ctx, "getent", "group", group); err != nil {
		return defect("reader-group-unresolvable", "the %s group was created but does not resolve as a group.", group)
	}
	return nil
}

// macOSRecord is the service account's directory record path.
const macOSRecord = "/Users/_onprem-ai"

// macOSRecovery is the manual step every macOS account defect names.
const macOSRecovery = "sudo dscl . -delete /Users/_onprem-ai"

// dsclAttributePresent parses the read's output, never its exit code: dscl
// prints 'No such key' and exits 0 for a missing attribute
// (install-compatibility.md, entry 2). The attribute line is the marker,
// so a multi-line value counts as present.
func (i *Installer) dsclAttributePresent(ctx context.Context, attribute string) bool {
	output, err := i.run(ctx, "dscl", ".", "-read", macOSRecord, attribute)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(output, "\n") {
		if strings.HasPrefix(line, attribute+":") {
			return true
		}
	}
	return false
}

func (i *Installer) dsclWrite(ctx context.Context, args ...string) error {
	if output, err := i.run(ctx, "dscl", args...); err != nil {
		return defect("macos-account-write-refused",
			"macOS directory services refused a service-account change (dscl %s): %s. If you retry after a partial failure, first remove the incomplete record: %s",
			strings.Join(args, " "), commandReason(output, err), macOSRecovery)
	}
	return nil
}

// ensureMacOSAttribute sets one attribute unless it already holds a value
// and verifies the write landed by reading it back: a dscl create on macOS
// 26.4.1 exited 0 without persisting (install-compatibility.md, entry 1).
func (i *Installer) ensureMacOSAttribute(ctx context.Context, attribute, value string) error {
	if i.dsclAttributePresent(ctx, attribute) {
		return nil
	}
	if err := i.dsclWrite(ctx, ".", "-create", macOSRecord, attribute, value); err != nil {
		return err
	}
	if !i.dsclAttributePresent(ctx, attribute) {
		return defect("macos-account-write-lost",
			"macOS accepted the service-account attribute %s but reading it back shows it absent: the write did not persist (install-compatibility.md, entry 1). Before retrying, remove the incomplete record: %s",
			attribute, macOSRecovery)
	}
	return nil
}

// nextMacOSSystemUID is the first free uid at or above start in the
// reserved role-account range; the search stops at 499 and reports
// exhaustion instead of stepping outside the range (entry 3).
func (i *Installer) nextMacOSSystemUID(ctx context.Context, start int) (int, error) {
	for candidate := start; candidate <= 499; candidate++ {
		output, err := i.run(ctx, "dscl", ".", "-search", "/Users", "UniqueID", strconv.Itoa(candidate))
		if err == nil && strings.TrimSpace(output) == "" {
			return candidate, nil
		}
	}
	return 0, defect("macos-uid-range-exhausted",
		"no free system uid is left in the macOS reserved range 200-499, so the service account cannot be created.")
}

func (i *Installer) macOSAccountResolves(ctx context.Context) bool {
	_, err := i.run(ctx, "id", "-u", i.layout.ServiceAccount)
	return err == nil
}

// ensureMacOSAccount follows the canonical recipe: the record is created
// bare and every attribute set in its own call; combining creation with an
// attribute write is the one form observed to lose the attribute.
func (i *Installer) ensureMacOSAccount(ctx context.Context) error {
	if i.macOSAccountResolves(ctx) && i.dsclAttributePresent(ctx, "UniqueID") && i.dsclAttributePresent(ctx, "PrimaryGroupID") {
		i.say("The service account is present and complete")
		return nil
	}
	if _, err := i.run(ctx, "dscl", ".", "-read", macOSRecord); err == nil {
		i.say("The service-account record exists but is incomplete; completing it")
	} else {
		i.say("Creating the service account")
		if err := i.dsclWrite(ctx, ".", "-create", macOSRecord); err != nil {
			return err
		}
	}
	uid, err := i.nextMacOSSystemUID(ctx, 200)
	if err != nil {
		return err
	}
	attributes := [][2]string{
		{"UniqueID", strconv.Itoa(uid)},
		// launchd derives the daemon's group from PrimaryGroupID when the
		// plist names no group; 20 is staff.
		{"PrimaryGroupID", "20"},
		{"RealName", "onprem.ai inference node"},
		{"Password", "*"},
		{"NFSHomeDirectory", i.layout.StateRoot},
		{"UserShell", "/usr/bin/false"},
	}
	for _, attribute := range attributes {
		if err := i.ensureMacOSAttribute(ctx, attribute[0], attribute[1]); err != nil {
			return err
		}
	}
	// DirectoryService resolves new records asynchronously (observed ~2 s).
	for attempt := 1; attempt <= 10; attempt++ {
		if i.macOSAccountResolves(ctx) {
			return nil
		}
		if attempt < 10 {
			if err := i.deps.Sleep(ctx, time.Second); err != nil {
				return err
			}
		}
	}
	state, _ := i.run(ctx, "dscl", ".", "-read", macOSRecord)
	lookup, lookupErr := i.run(ctx, "id", "-u", i.layout.ServiceAccount)
	return defect("macos-account-unresolvable",
		"the service account was written but does not resolve as a user (%s). The record now holds:\n%s\nmacOS accepted every account write, so this is a defect in the installer or the operating system's account handling. Before retrying, remove the incomplete record: %s",
		commandReason(lookup, lookupErr), strings.TrimSpace(state), macOSRecovery)
}

// commandReason is the command's own words when it printed any, else the
// error's.
func commandReason(output string, err error) string {
	if trimmed := strings.TrimSpace(output); trimmed != "" {
		return trimmed
	}
	if err != nil {
		return err.Error()
	}
	return "no reason given"
}
