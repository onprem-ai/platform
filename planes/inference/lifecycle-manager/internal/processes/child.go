package processes

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"time"
)

// Child is the process capability the supervisor consumes. Wait is called
// once and returns only after exit and output capture complete; signaling
// may run concurrently with Wait.
type Child interface {
	PID() int
	Wait() (int, error)
	Terminate() error
	Kill() error
}

type osChild struct{ command *exec.Cmd }

func (c *osChild) PID() int         { return c.command.Process.Pid }
func (c *osChild) Terminate() error { return signalProcessGroup(c.PID(), sigTerm) }
func (c *osChild) Kill() error      { return signalProcessGroup(c.PID(), sigKill) }
func (c *osChild) Wait() (int, error) {
	err := c.command.Wait()
	return *exitCodeToInt(err), err
}

func exitCodeToInt(waitError error) *int {
	var exitError *exec.ExitError
	if errors.As(waitError, &exitError) {
		code := exitError.ExitCode()
		return &code
	}
	code := 0
	if waitError != nil {
		code = -1
	}
	return &code
}

// StartChild is the OS adapter. It owns creation and output plumbing;
// its caller owns the returned child's lifetime and must Wait.
func StartChild(spec Spec, stdout, stderr io.Writer) (Child, error) {
	info, err := os.Stat(spec.Executable)
	if err != nil {
		return nil, fmt.Errorf("managed executable is missing at %s; install the package containing the pinned binary for this operating system and architecture: %w", spec.Executable, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("managed executable path is a directory: %s", spec.Executable)
	}
	if info.Mode()&0o111 == 0 {
		return nil, fmt.Errorf("managed executable is not executable: %s", spec.Executable)
	}
	// Replace does not own this process's lifetime; the supervisor does.
	command := exec.Command(spec.Executable, spec.Arguments...) //nolint:gosec,noctx // validated managed executable with a supervisor-owned lifetime
	command.Dir = spec.WorkingDirectory
	command.Env = append(os.Environ(), environmentSlice(spec.Environment)...)
	command.SysProcAttr = processGroupAttr()
	command.WaitDelay = time.Duration(spec.StopTimeoutSeconds * float64(time.Second))
	command.Stdout, command.Stderr = stdout, stderr
	if err := command.Start(); err != nil {
		return nil, fmt.Errorf("spawn of %s at %s failed: %w", spec.Name, spec.Executable, err)
	}
	return &osChild{command: command}, nil
}
