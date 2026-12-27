// Command machine-address-detector detects this machine's addresses and
// writes them to a file the control plane's services read: the LAN address
// other machines reach this machine at, and every address of the machine with
// its hostname, which the edge proxy's certificates name. While the API answers over
// plain HTTP too, the file also names that port (the variable API_HTTP_PORT): the
// control plane reads it here, because a variable of its own would restart it at
// every change.
//
// It runs as a compose service with the machine's network (network_mode:
// host), because a container on a bridge network sees only its own
// interfaces. It opens no listening socket and sends nothing: the default
// route's source address comes from a UDP connect, which sends no packet. It
// detects at start and then every -interval, and writes the file only when
// its content changes, atomically (a temporary file in the same directory,
// synced, then renamed), so a reader sees the previous file or the new one,
// never a partial one.
//
// The detection is the installer's (internal/controlplane, MachineAddresses),
// so there is one implementation of what this machine's addresses are.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
)

const defaultOutputFile = "/var/lib/onprem-ai/machine-addresses/machine-addresses.json"

// machineAddressesFile is the file's content. LANAddress is null when the
// machine has no address other machines can reach it at.
// APIHTTPPort is absent while plain HTTP is off.
type machineAddressesFile struct {
	LANAddress       *string  `json:"lan_address"`
	MachineAddresses []string `json:"machine_addresses"`
	APIHTTPPort      int      `json:"api_http_port,omitempty"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(arguments []string, stderr io.Writer) int {
	flags := flag.NewFlagSet("machine-address-detector", flag.ContinueOnError)
	flags.SetOutput(stderr)
	outputFile := flags.String("output-file", defaultOutputFile,
		"the file this machine's addresses are written to, as JSON: lan_address (the source address of the machine's default route, "+
			"never a container network's; null without a default route) and machine_addresses (every interface address, "+
			"container networks' last, then the hostname), and api_http_port while the variable API_HTTP_PORT names one")
	interval := flags.Duration("interval", 30*time.Second, "how often the addresses are detected again")
	health := flags.Bool("health", false,
		"check that -output-file exists and holds the addresses, and exit: 0 when it does, 1 with the reason (the container health check)")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	if *health {
		if err := checkHealth(*outputFile); err != nil {
			_, _ = fmt.Fprintln(stderr, err)
			return 1
		}
		return 0
	}
	if *interval <= 0 {
		_, _ = fmt.Fprintf(stderr, "-interval must be a positive duration, not %s\n", *interval)
		return 2
	}

	apiHTTPPort, err := parseAPIHTTPPort(os.Getenv("API_HTTP_PORT"))
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	detector := &detector{
		outputFile:  *outputFile,
		detect:      controlplane.DetectMachineAddresses,
		apiHTTPPort: apiHTTPPort,
		logger:      slog.New(slog.NewTextHandler(stderr, nil)),
	}
	detector.logger.Info("the machine address detector starts", "output_file", *outputFile, "interval", interval.String())
	detector.loop(ctx, *interval)
	detector.logger.Info("the machine address detector stops")
	return 0
}

// parseAPIHTTPPort reads the plain HTTP port; 0 when none is open.
func parseAPIHTTPPort(value string) (int, error) {
	if value == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("API_HTTP_PORT=%s is not a port: a number from 1 to 65535", value)
	}
	return port, nil
}

// detector detects the machine's addresses and keeps the output file current.
type detector struct {
	outputFile  string
	detect      func() (controlplane.DetectedMachineAddresses, error)
	apiHTTPPort int
	logger      *slog.Logger
}

// loop runs one cycle at once and one every interval until ctx ends. A failed
// cycle is logged by cycle and retried at the next tick.
func (d *detector) loop(ctx context.Context, interval time.Duration) {
	_ = d.cycle()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = d.cycle()
		}
	}
}

// cycle detects once and writes the file when its content changed. It answers
// whether it wrote, and logs every failure with its complete reason.
func (d *detector) cycle() bool {
	detected, err := d.detect()
	if err != nil {
		// Without the interfaces the list would hold the hostname alone:
		// writing it would drop every address from the certificates.
		d.logger.Error("could not detect this machine's addresses; the file keeps its previous content and detection is retried",
			"output_file", d.outputFile, "error", err.Error())
		return false
	}
	content, err := render(detected, d.apiHTTPPort)
	if err != nil {
		d.logger.Error("could not encode this machine's addresses", "error", err.Error())
		return false
	}
	current, err := os.ReadFile(d.outputFile)
	if err == nil && bytes.Equal(current, content) {
		return false
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		d.logger.Warn("could not read the current addresses file; writing it again", "output_file", d.outputFile, "error", err.Error())
	}
	if err := writeAtomically(d.outputFile, content); err != nil {
		d.logger.Error("could not write this machine's addresses; retrying at the next detection",
			"output_file", d.outputFile, "error", err.Error())
		return false
	}
	d.logger.Info("wrote this machine's addresses", "output_file", d.outputFile,
		"lan_address", detected.LANAddress, "machine_addresses", detected.MachineAddresses)
	return true
}

// render is the file's content: the JSON object and a newline.
func render(detected controlplane.DetectedMachineAddresses, apiHTTPPort int) ([]byte, error) {
	file := machineAddressesFile{MachineAddresses: detected.MachineAddresses, APIHTTPPort: apiHTTPPort}
	if file.MachineAddresses == nil {
		file.MachineAddresses = []string{}
	}
	if detected.LANAddress != "" {
		lan := detected.LANAddress
		file.LANAddress = &lan
	}
	content, err := json.Marshal(file)
	if err != nil {
		return nil, err
	}
	return append(content, '\n'), nil
}

// writeAtomically replaces path with content: a temporary file in the same
// directory, mode 0644, synced, then renamed over path, and the directory
// synced so the rename survives a power loss.
func writeAtomically(path string, content []byte) error {
	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("could not create a temporary file in %s: %w", directory, err)
	}
	name := temporary.Name()
	written := false
	defer func() {
		if !written {
			_ = temporary.Close()
			_ = os.Remove(name)
		}
	}()
	if _, err := temporary.Write(content); err != nil {
		return fmt.Errorf("could not write %s: %w", name, err)
	}
	if err := temporary.Chmod(0o644); err != nil {
		return fmt.Errorf("could not set the mode of %s: %w", name, err)
	}
	if err := temporary.Sync(); err != nil {
		return fmt.Errorf("could not sync %s: %w", name, err)
	}
	if err := temporary.Close(); err != nil {
		return fmt.Errorf("could not close %s: %w", name, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("could not rename %s to %s: %w", name, path, err)
	}
	written = true
	parent, err := os.Open(directory) //nolint:gosec // the output file's own directory
	if err != nil {
		return fmt.Errorf("wrote %s, but could not open its directory to sync it: %w", path, err)
	}
	defer func() { _ = parent.Close() }()
	if err := parent.Sync(); err != nil {
		return fmt.Errorf("wrote %s, but could not sync its directory: %w", path, err)
	}
	return nil
}

// checkHealth answers nil when the file exists and holds the addresses. The
// file is in a volume that stays through an update, so until this program's
// first write the file is the one another release wrote: a field this version
// does not know is ignored (docs/architecture/updates.md, "What more than one
// release reads is read tolerantly").
func checkHealth(path string) error {
	content, err := os.ReadFile(path) //nolint:gosec // the file this program writes
	if err != nil {
		return fmt.Errorf("the machine's addresses are not written yet: %w", err)
	}
	var file machineAddressesFile
	if err := json.NewDecoder(bytes.NewReader(content)).Decode(&file); err != nil {
		return fmt.Errorf("%s does not hold the machine's addresses as JSON: %w", path, err)
	}
	if file.MachineAddresses == nil {
		return fmt.Errorf("%s has no machine_addresses list", path)
	}
	return nil
}
