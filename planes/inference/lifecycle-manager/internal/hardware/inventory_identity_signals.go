package hardware

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// The hardware fingerprint's machine-identity signals, Linux side. Every read
// is an honest absence when it cannot be made: the strong DMI facts are root
// only, the TPM read needs tpm2-tools and the endorsement hierarchy, and a
// machine without a TPM, a disk, or an interface answers nil or empty — never
// an error that would cost the rest of the inventory. The install procedure
// grants the service account the root-only reads; without the grant the
// fingerprint degrades to the unprivileged tiers and the control plane says so
// with the absent fields.

// machineIDReadFile is the /etc/machine-id read seam, injectable for tests.
var machineIDReadFile = func() ([]byte, error) {
	return os.ReadFile("/etc/machine-id") //nolint:gosec // the node's own machine id, a constant path from code; never operator input
}

// linuxMachineID reads the operating system installation's identity; it
// survives a node reinstall and changes on an operating system reinstall,
// which is why the fingerprint ranks it below every hardware tier.
func linuxMachineID() *string {
	content, err := machineIDReadFile()
	if err != nil {
		return nil
	}
	value := strings.TrimSpace(string(content))
	if value == "" {
		return nil
	}
	return &value
}

// netInterfacesReadDir and netInterfaceReadFile are the sysfs network seams,
// injectable for tests.
var (
	netInterfacesReadDir = func() ([]os.DirEntry, error) { return os.ReadDir("/sys/class/net") }
	//nolint:gosec // paths assembled from sysfs interface names plus constant field names from code; never operator input
	netInterfaceReadFile   = os.ReadFile
	netInterfaceStatExists = func(path string) bool { _, err := os.Stat(path); return err == nil }
)

// physicalMACAddresses reads the physical network interfaces' MAC addresses,
// sorted. An interface is physical when sysfs carries its device link —
// bonds, bridges, veths, tun/tap, and containers' interfaces are software
// artifacts an operator can rebuild, and a fingerprint made of them would
// survive nothing worth surviving.
func physicalMACAddresses() []string {
	entries, err := netInterfacesReadDir()
	if err != nil {
		return nil
	}
	macs := make([]string, 0, len(entries))
	for _, entry := range entries {
		base := filepath.Join("/sys/class/net", entry.Name())
		if !netInterfaceStatExists(filepath.Join(base, "device")) {
			continue // a software interface; it does not identify the machine
		}
		content, err := netInterfaceReadFile(filepath.Join(base, "address"))
		if err != nil {
			continue
		}
		mac := strings.ToLower(strings.TrimSpace(string(content)))
		if mac == "" {
			continue
		}
		macs = append(macs, mac)
	}
	sort.Strings(macs)
	return macs
}

// nvmeDirReadDir, diskSerialReadFile, and diskByIDReadDir are the disk seams,
// injectable for tests.
var (
	nvmeDirReadDir = func() ([]os.DirEntry, error) { return os.ReadDir("/sys/class/nvme") }
	//nolint:gosec // paths assembled from sysfs controller names plus a constant field name from code; never operator input
	diskSerialReadFile = os.ReadFile
	diskByIDReadDir    = func() ([]os.DirEntry, error) { return os.ReadDir("/dev/disk/by-id") }
)

// diskSerials reads the local disks' serial numbers, sorted, removable disks
// excluded. NVMe serials are world-readable under sysfs; SATA serials ride the
// udev names in /dev/disk/by-id (ata-<model>_<serial>, the serial after the
// last underscore, partition suffixes skipped) because the SATA identify data
// itself needs a privileged ioctl. USB and SD media (usb-, mmc- names) are
// removable and excluded: a fingerprint tier made of them would change with
// every plugged-in stick.
func diskSerials() []string {
	serials := make([]string, 0, 8)
	if entries, err := nvmeDirReadDir(); err == nil {
		for _, entry := range entries {
			content, err := diskSerialReadFile(filepath.Join("/sys/class/nvme", entry.Name(), "serial"))
			if err != nil {
				continue
			}
			serial := strings.TrimSpace(string(content))
			if serial != "" {
				serials = append(serials, serial)
			}
		}
	}
	if entries, err := diskByIDReadDir(); err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "ata-") || strings.Contains(name, "-part") {
				continue
			}
			serial := name[strings.LastIndex(name, "_")+1:]
			if serial != "" && serial != name {
				serials = append(serials, serial)
			}
		}
	}
	sort.Strings(serials)
	return dedupeSortedStrings(serials)
}

// tpmEkRead is the TPM endorsement-key read seam, injectable for tests. It
// reads the EK public half from the standard persistent handles — RSA first,
// ECC second — and returns the PEM body as one opaque string; the endorsement
// key is created at TPM manufacture and cannot be copied to another chip, so
// it is the fingerprint's strongest tier.
var tpmEkRead = func() (string, error) {
	for _, handle := range []string{"0x81010001", "0x81010002"} {
		output, err := exec.Command( //nolint:gosec,noctx // tpm2-tools, a fixed binary with constant arguments and no input; the inventory collection chain is synchronous and context-free
			"tpm2_readpublic", "-c", handle, "-f", "pem", "-o", "/dev/stdout",
		).Output()
		if err != nil {
			continue // no tpm2-tools, no TPM, or this handle's algorithm is absent: the next handle, then absence
		}
		if key := pemBody(string(output)); key != "" {
			return key, nil
		}
	}
	return "", fmt.Errorf("the TPM endorsement key public half could not be read")
}

// pemBody strips a PEM envelope down to its base64 payload joined into one
// opaque line; an empty or non-PEM input answers "" — never a guess.
func pemBody(pem string) string {
	if !strings.Contains(pem, "-----BEGIN") {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(pem), "\n")
	body := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "-----") {
			continue
		}
		body = append(body, line)
	}
	return strings.Join(body, "")
}

func dedupeSortedStrings(values []string) []string {
	deduped := make([]string, 0, len(values))
	for index, value := range values {
		if index > 0 && value == values[index-1] {
			continue
		}
		deduped = append(deduped, value)
	}
	return deduped
}

// machineIdentityFileRead is the machine identity helper's output read seam,
// injectable for tests.
//
//nolint:gosec // the machine identity helper's output at the configured path; never operator input
var machineIdentityFileRead = os.ReadFile

// machineIdentityFile is the shape the machine identity helper writes: the
// machine-identity facts that need privilege to read, collected at every boot
// by a root-run oneshot into /run/onprem-ai/machine-identity.json (root-owned,
// readable by the service account's group), so the unprivileged service
// account can still answer the
// hardware fingerprint's strong tiers. Every field may be empty -- the
// helper writes what the machine answered, nothing invented.
type machineIdentityFile struct {
	ProductUUID    string `json:"product_uuid"`
	ProductSerial  string `json:"product_serial"`
	BoardSerial    string `json:"board_serial"`
	ChassisSerial  string `json:"chassis_serial"`
	TpmEkPublicKey string `json:"tpm_ek_public_key"`
}

// fillMachineIdentityAbsences fills the privileged facts the direct reads
// could not make from the helper's output. Direct reads always win: the file
// is the fallback for a node whose service account cannot read the 0400 DMI
// files or the TPM, never a second opinion over them. An absent or malformed
// file is the no-grant case -- every fact stays the honest absence it
// already was.
func fillMachineIdentityAbsences(inventory *Inventory, path string) {
	if path == "" {
		return
	}
	content, err := machineIdentityFileRead(path)
	if err != nil {
		return // no helper output: the install grant was not made
	}
	var collected machineIdentityFile
	if err := json.Unmarshal(content, &collected); err != nil {
		return // malformed helper output: the absences stay, never a guess
	}
	if inventory.System.ProductUUID == nil && collected.ProductUUID != "" {
		inventory.System.ProductUUID = &collected.ProductUUID
	}
	if inventory.System.Serial == nil && collected.ProductSerial != "" {
		inventory.System.Serial = &collected.ProductSerial
	}
	if inventory.System.ChassisSerial == nil && collected.ChassisSerial != "" {
		inventory.System.ChassisSerial = &collected.ChassisSerial
	}
	if inventory.Baseboard != nil && inventory.Baseboard.Serial == nil && collected.BoardSerial != "" {
		inventory.Baseboard.Serial = &collected.BoardSerial
	}
	if inventory.TpmEkPublicKey == nil && collected.TpmEkPublicKey != "" {
		inventory.TpmEkPublicKey = &collected.TpmEkPublicKey
	}
}
