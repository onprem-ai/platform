package installer

import (
	"context"
	"os/exec"
	"strings"
)

// OSRunner runs real commands through os/exec, combining stdout and stderr
// so a refusal's own words reach the operator message.
type OSRunner struct{}

// Run executes the command and returns its combined output.
func (OSRunner) Run(ctx context.Context, name string, args ...string) (string, error) {
	output, err := exec.CommandContext(ctx, name, args...).CombinedOutput() //nolint:gosec // the installer's own fixed command vocabulary over os/exec; every argument is a layout path or a value the installer computed
	return strings.TrimRight(string(output), "\n"), err
}
