package controlplane

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// portHolder says whether a program on this machine listens on a TCP port, and
// which one as far as the system tells. A port that cannot be tried counts as
// free: the start of the control plane says what is wrong with it then.
func (m Machine) portHolder(port int) (holder string, taken bool) {
	if m.PortHolder != nil {
		return m.PortHolder(port)
	}
	if m.Root != "" {
		return "", false
	}
	listener, err := net.Listen("tcp", ":"+strconv.Itoa(port)) //nolint:gosec // opened and closed at once, on the address the engine publishes on
	if err == nil {
		_ = listener.Close()
		return "", false
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		return "", false
	}
	return listeningProgram("/proc", port), true
}

// listeningProgram names the program that listens on a TCP port, from Linux's
// process list under proc.
func listeningProgram(proc string, port int) string {
	const unnamed = "another program"
	inodes := listeningSockets(proc, port)
	if len(inodes) == 0 {
		return unnamed
	}
	descriptors, err := filepath.Glob(filepath.Join(proc, "[0-9]*", "fd", "*"))
	if err != nil {
		return unnamed
	}
	for _, descriptor := range descriptors {
		target, err := os.Readlink(descriptor)
		if err != nil || !slices.Contains(inodes, target) {
			continue
		}
		process := filepath.Dir(filepath.Dir(descriptor))
		name, err := os.ReadFile(filepath.Join(process, "comm")) //nolint:gosec // a process's name in Linux's process list
		if err != nil {
			return unnamed
		}
		program := strings.TrimSpace(string(name))
		if program == "docker-proxy" {
			return fmt.Sprintf("another container (sudo docker ps --filter publish=%d names it)", port)
		}
		return fmt.Sprintf("the program %s (process %s)", program, filepath.Base(process))
	}
	return unnamed
}

// listeningSockets are the sockets that listen on port, as a process's open
// files name them (socket:[inode]).
func listeningSockets(proc string, port int) []string {
	const listening = "0A"
	var sockets []string
	for _, table := range []string{"tcp", "tcp6"} {
		content, err := os.ReadFile(filepath.Join(proc, "net", table)) //nolint:gosec // Linux's socket tables
		if err != nil {
			continue
		}
		lines := bufio.NewScanner(bytes.NewReader(content))
		for lines.Scan() {
			// sl local_address rem_address st tx:rx tr:when retrnsmt uid timeout inode
			fields := strings.Fields(lines.Text())
			if len(fields) < 10 || fields[3] != listening {
				continue
			}
			_, hexPort, _ := strings.Cut(fields[1], ":")
			if number, err := strconv.ParseUint(hexPort, 16, 16); err == nil && int(number) == port {
				sockets = append(sockets, "socket:["+fields[9]+"]")
			}
		}
	}
	return sockets
}
