package engine

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// CommandVersions names each engine command on this machine with its version,
// as the command itself prints it ("podman version 5.4.0", "Docker version
// 28.1.1, build 4eba377"). A Podman machine has both: Podman, and the docker
// command line that drives it. It runs only the commands, never asks the
// engine's socket: a failure's Context line reads it, and the failure is often
// an engine that does not answer.
func CommandVersions() string {
	var found []string
	for _, name := range []string{"podman", "docker"} {
		if _, err := exec.LookPath(name); err != nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		output, err := exec.CommandContext(ctx, name, "--version").Output()
		cancel()
		fields := strings.Fields(strings.ReplaceAll(string(output), ",", " "))
		if err != nil || len(fields) < 3 {
			found = append(found, name+" (no version: "+strings.TrimSpace(fmt.Sprint(err, " ", string(output)))+")")
			continue
		}
		found = append(found, name+" "+fields[2])
	}
	if len(found) == 0 {
		return "no podman or docker command"
	}
	return strings.Join(found, ", ")
}
