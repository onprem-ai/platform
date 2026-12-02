// The exporter's counters file: the pinned image's own default counter set
// with eight rows active beyond it — the four NVLink error counter rows the
// image ships commented (so the fleet's NVLink systems, H100 through GB200,
// expose their link-error series from the day they join), the two volatile
// ECC error fields and the two throttling-violation durations the health
// rules evaluate (an unenabled row means the exporter never exposes the
// family, and a rule that evaluates an unexposed family can never fire —
// the defect this file's completeness test pins shut). The image ships
// exactly those rows commented out in
// /etc/dcgm-exporter/default-counters.csv; this file is that file byte for
// byte except the eight rows, so every counter the default set collects is
// collected unchanged and the exporter's behavior differs only by the
// added families.

package dcgm

import (
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
)

// exporterCountersCSV is the counters file the exporter is pointed at: the
// pinned image's default-counters.csv with eight rows active — the four
// NVLink error counter rows (DCGM_FI_DEV_NVLINK_CRC_FLIT_ERROR_COUNT_TOTAL,
// DCGM_FI_DEV_NVLINK_CRC_DATA_ERROR_COUNT_TOTAL,
// DCGM_FI_DEV_NVLINK_REPLAY_ERROR_COUNT_TOTAL,
// DCGM_FI_DEV_NVLINK_RECOVERY_ERROR_COUNT_TOTAL), the two volatile ECC
// error fields the health rules evaluate (DCGM_FI_DEV_ECC_SBE_VOL_TOTAL,
// DCGM_FI_DEV_ECC_DBE_VOL_TOTAL), and the two violation durations
// (DCGM_FI_DEV_POWER_VIOLATION, DCGM_FI_DEV_THERMAL_VIOLATION). Memory
// temperature (DCGM_FI_DEV_MEMORY_TEMP) is already active in the default
// set.
//
//go:embed counters.csv
var exporterCountersCSV []byte

// The counters file's places and flag: the node-owned path it is written to
// inside this node's data directory, the read-only path it is bind-mounted
// at inside the exporter container, and the exporter's own flag that points
// the exporter at it. The container path is deliberately distinct from the
// image's /etc/dcgm-exporter/default-counters.csv so the mounted file never
// shadows the image's own copy an operator compares against.
const (
	countersDirectoryName = "dcgm-exporter"
	countersFileName      = "counters.csv"
	// exporterCountersFlag is dcgm-exporter 4.x's counters-file flag, short
	// form of --collectors, verified against the pinned image's own help
	// output (`-h`).
	exporterCountersFlag  = "-f"
	containerCountersPath = "/etc/dcgm-exporter/counters.csv"
)

// CountersDirectory is the directory of the exporter's counters file, which
// the exporter container mounts read-only.
func CountersDirectory(dataDirectory string) string {
	return filepath.Join(dataDirectory, countersDirectoryName)
}

// exporterCountersHostPath is where the manager writes the counters file
// inside this node's data directory.
func exporterCountersHostPath(dataDirectory string) string {
	return filepath.Join(dataDirectory, countersDirectoryName, countersFileName)
}

// writeExporterCounters installs the embedded counters file into this node's
// data directory and returns its host path. The write is atomic the way every
// node-owned file's is — a fresh temporary file beside the destination,
// fsync, then rename — so a crash mid-write can never leave a partial file
// for the next boot's exporter container to mount.
func writeExporterCounters(dataDirectory string) (string, error) {
	if dataDirectory == "" {
		return "", fmt.Errorf(
			"the manager was constructed without this node's data directory, so the exporter's " +
				"counters file has nowhere to go")
	}
	directory := filepath.Dir(exporterCountersHostPath(dataDirectory))
	if err := os.MkdirAll(directory, 0o755); err != nil { //nolint:gosec // 0o755 matches the node's other daemon-read directories (the model-weights root): the Docker daemon must traverse it to bind-mount the file
		return "", fmt.Errorf("could not create the DCGM exporter counters directory at %s: %w", directory, err)
	}
	path := exporterCountersHostPath(dataDirectory)
	temporaryPath := filepath.Join(directory, fmt.Sprintf(".%s.%d.tmp", countersFileName, os.Getpid()))
	defer func() { _ = os.Remove(temporaryPath) }()
	file, err := os.OpenFile(temporaryPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644) //nolint:gosec // 0o644 matches the node's operator-readable state files; the counter list holds nothing secret
	if err != nil {
		return "", fmt.Errorf("could not create the DCGM exporter counters file at %s: %w", temporaryPath, err)
	}
	if _, err := file.Write(exporterCountersCSV); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("could not write the DCGM exporter counters file at %s: %w", temporaryPath, err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return "", fmt.Errorf("could not flush the DCGM exporter counters file at %s: %w", temporaryPath, err)
	}
	if err := file.Close(); err != nil {
		return "", fmt.Errorf("could not close the DCGM exporter counters file at %s: %w", temporaryPath, err)
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return "", fmt.Errorf("could not install the DCGM exporter counters file at %s: %w", path, err)
	}
	return path, nil
}
