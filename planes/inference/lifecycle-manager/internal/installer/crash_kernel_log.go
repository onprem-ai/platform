// The kdump kernel log, handed to the inference node. When the kernel panics
// (an out-of-memory panic with vm.panic_on_oom set, a driver fault), kdump
// writes the kernel log of the boot that died to
// /var/crash/<directory>/vmcore-dmesg.txt, mode 0600, root's: the one record
// that names the cause, and one the node's service account cannot read.
//
// A root oneshot unit, wanted by the node's unit and ordered before it,
// copies the end of the newest such file into the runtime directory for the
// service account's group, and writes its answer last. The node, which knows
// when its previous process started, decides whether the copy belongs to the
// restart it reports (internal/errorreports). The unit decides nothing and
// reads no file the service account writes: it lists root's own crash
// directory and writes only root's runtime directory (L1).
//
// The program is /bin/sh with the script in the unit itself, not a file in
// root's program directory: the unit is what every software update writes
// (rootUnits), so the script reaches every machine with the release that
// carries it, and no new program needs its SELinux label restored.

package installer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
)

// crashKernelLogScript is the unit's shell script over its paths: the newest
// vmcore-dmesg.txt by modification time, its last config.CrashKernelLogTailBytes
// copied with the source's modification time, for the group; the answer
// ("copied <path>" or "none") written last. The answer is removed first, so
// a run that fails partway leaves no answer from an earlier run behind, and
// the node says the copy did not complete.
func crashKernelLogScript(crashDirectory, copyPath, resultPath, group string) string {
	statements := []string{
		"set -eu",
		fmt.Sprintf(`copy=%s`, copyPath),
		fmt.Sprintf(`result=%s`, resultPath),
		`rm -f "$result" "$result.incoming" "$copy.incoming"`,
		`newest=`,
		fmt.Sprintf(`for file in %s/*/vmcore-dmesg.txt; do if [ -f "$file" ] && { [ -z "$newest" ] || [ "$file" -nt "$newest" ]; }; then newest=$file; fi; done`,
			crashDirectory),
		`if [ -z "$newest" ]; then rm -f "$copy"; echo none > "$result.incoming"; else ` +
			fmt.Sprintf(`tail -c %d "$newest" > "$copy.incoming"; `, config.CrashKernelLogTailBytes) +
			`touch -r "$newest" "$copy.incoming"; ` +
			fmt.Sprintf(`chgrp %s "$copy.incoming"; `, group) +
			`chmod 0640 "$copy.incoming"; mv -f "$copy.incoming" "$copy"; echo "copied $newest" > "$result.incoming"; fi`,
		fmt.Sprintf(`chgrp %s "$result.incoming"`, group),
		`chmod 0640 "$result.incoming"`,
		`mv -f "$result.incoming" "$result"`,
	}
	return strings.Join(statements, "; ")
}

// systemdEscapeCommandLine escapes a command line's argument for a unit
// file: systemd expands $ and % itself, so a literal one is doubled.
func systemdEscapeCommandLine(text string) string {
	return strings.NewReplacer("$", "$$", "%", "%%").Replace(text)
}

// crashKernelLogUnit is the unit: root, oneshot, wanted by the node's unit
// and ordered before it, so it runs before every start of the node. Wanted,
// not required: a failure is in its own log, the node starts anyway, and the
// node's report says the copy did not complete and where to look.
func (i *Installer) crashKernelLogUnit() string {
	node := filepath.Base(i.layout.ServiceFile)
	script := crashKernelLogScript(config.KdumpCrashDirectory, i.layout.CrashKernelLogFile(), i.layout.CrashKernelLogResultFile(),
		i.layout.ServiceGroup)
	return fmt.Sprintf(`[Unit]
Description=onprem.ai inference node: hand it the newest kdump kernel log
Before=%[1]s

[Service]
Type=oneshot
User=root
# No sandboxing options, like the other root units: it reads root's own
# crash directory and writes only root's runtime directory, which the service
# account's group may read. It reads nothing the service account writes.
ExecStart=/bin/sh -c '%[2]s'

[Install]
WantedBy=%[1]s
`, node, systemdEscapeCommandLine(script))
}

// wantedByNode says whether a unit is enabled the way the node's helper
// units are: the node's unit wants it.
func (i *Installer) wantedByNode(unitFile string) bool {
	_, err := os.Lstat(i.path(filepath.Join(filepath.Dir(unitFile), filepath.Base(i.layout.ServiceFile)+".wants", filepath.Base(unitFile))))
	return err == nil
}

// enableCrashKernelLogUnit enables the crash kernel log unit and runs it now,
// unless the node's unit wants it already. The caller has made the service
// manager read the unit.
func (i *Installer) enableCrashKernelLogUnit(ctx context.Context) error {
	if i.layout.CrashKernelLogUnitFile == "" || i.wantedByNode(i.layout.CrashKernelLogUnitFile) {
		return nil
	}
	return i.systemctlChange(ctx, "enable", "--now", filepath.Base(i.layout.CrashKernelLogUnitFile))
}
