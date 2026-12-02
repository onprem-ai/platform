package main

import (
	"fmt"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/hardware"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/operatormessage"
)

// doctorPanicOnOutOfMemoryRow is the machine's vm.panic_on_oom in the
// doctor's report: the running kernel's value, the sysctl lines that set it,
// and, when it is not 0, the warning with what it costs and the fix. A
// warning, never a reason the node is not working as configured: the node
// works, and the setting is the machine administrator's
// (docs/architecture/inference-node-operations-requirements.md, O6).
type doctorPanicOnOutOfMemoryRow struct {
	// Value is /proc/sys/vm/panic_on_oom; empty when it could not be read.
	Value string `json:"value"`
	// SetIn are the sysctl configuration lines that set it.
	SetIn []string `json:"set_in"`
	// Finding is the warning, or why the setting could not be checked;
	// null at 0.
	Finding *operatormessage.Message `json:"finding"`
}

// doctorPanicOnOutOfMemoryOf reads the setting under root ("/" on the
// machine).
func doctorPanicOnOutOfMemoryOf(root string) doctorPanicOnOutOfMemoryRow {
	setting, err := hardware.ReadPanicOnOutOfMemory(root)
	row := doctorPanicOnOutOfMemoryRow{Value: setting.Value, SetIn: setting.SetIn}
	if row.SetIn == nil {
		row.SetIn = []string{}
	}
	if err != nil {
		row.Finding = &operatormessage.Message{
			What:  "Whether this machine restarts when it runs out of memory could not be checked.",
			Cause: []string{err.Error()},
			Fix:   []string{"Run the check again with root rights: sudo onprem-ai-node doctor"},
		}
		return row
	}
	if warning := setting.Warning(); warning != nil {
		row.Finding = warning
	}
	return row
}

// doctorPanicOnOutOfMemoryLines render the setting for the operator: always
// one line at least, so its absence never reads as "not checked".
func doctorPanicOnOutOfMemoryLines(row doctorPanicOnOutOfMemoryRow) []string {
	if row.Finding == nil {
		return []string{fmt.Sprintf("Out of memory: the kernel stops one process, not the machine (vm.panic_on_oom = %s).", row.Value)}
	}
	return row.Finding.Lines("Out of memory: ")
}
