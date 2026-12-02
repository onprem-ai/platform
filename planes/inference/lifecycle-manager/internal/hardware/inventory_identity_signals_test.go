package hardware

import (
	"os"
	"strings"
	"testing"
)

// The hardware fingerprint's machine-identity signals: every read an honest
// absence when it cannot be made, and every fact carried through to the wire.

func deref(value *string) string {
	if value == nil {
		return "<nil>"
	}
	return *value
}

type fakeDirEntry struct{ name string }

func (entry fakeDirEntry) Name() string               { return entry.name }
func (entry fakeDirEntry) IsDir() bool                { return false }
func (entry fakeDirEntry) Type() os.FileMode          { return 0 }
func (entry fakeDirEntry) Info() (os.FileInfo, error) { return nil, os.ErrNotExist }

func overrideDMI(t *testing.T, values map[string]string) {
	t.Helper()
	originalDMI := dmiReadFile
	dmiReadFile = func(name string) ([]byte, error) {
		if value, ok := values[name]; ok {
			return []byte(value), nil
		}
		return nil, os.ErrNotExist
	}
	t.Cleanup(func() { dmiReadFile = originalDMI })
}

func TestLinuxHardwareCollectsDMIIdentityFactsAndMachineID(t *testing.T) {
	overrideDMI(t, map[string]string{
		"sys_vendor":     "Supermicro",
		"product_name":   "AS -4125GS-TNRT",
		"product_uuid":   "4c4c4544-0042-3510-8054-b4c04f4e3510",
		"product_serial": "S1234567890",
		"board_serial":   "B0987654321",
		"chassis_serial": "C1122334455",
	})
	originalMachineID := machineIDReadFile
	machineIDReadFile = func() ([]byte, error) { return []byte("6d1b1b6b8b5c4e2f9a0d1e2f3a4b5c6d\n"), nil }
	t.Cleanup(func() { machineIDReadFile = originalMachineID })

	operatingSystem, system, baseboard, _, _ := linuxHardware()

	if system.ProductUUID == nil || *system.ProductUUID != "4c4c4544-0042-3510-8054-b4c04f4e3510" {
		t.Fatalf("ProductUUID = %v", system.ProductUUID)
	}
	if system.Serial == nil || *system.Serial != "S1234567890" {
		t.Fatalf("Serial = %v", system.Serial)
	}
	if system.ChassisSerial == nil || *system.ChassisSerial != "C1122334455" {
		t.Fatalf("ChassisSerial = %v", system.ChassisSerial)
	}
	if baseboard == nil || baseboard.Serial == nil || *baseboard.Serial != "B0987654321" {
		t.Fatalf("Baseboard.Serial = %v", baseboard)
	}
	if operatingSystem.MachineID == nil || *operatingSystem.MachineID != "6d1b1b6b8b5c4e2f9a0d1e2f3a4b5c6d" {
		t.Fatalf("MachineID = %v", operatingSystem.MachineID)
	}
}

func TestRootOnlyDMIIdentityFactsAreHonestAbsences(t *testing.T) {
	// The four strong DMI facts are 0400 root; a node without the install-time
	// grant answers nil for each and the rest of the inventory still builds.
	overrideDMI(t, map[string]string{"sys_vendor": "Supermicro", "product_name": "AS -4125GS-TNRT"})
	originalMachineID := machineIDReadFile
	machineIDReadFile = func() ([]byte, error) { return nil, os.ErrNotExist }
	t.Cleanup(func() { machineIDReadFile = originalMachineID })

	operatingSystem, system, baseboard, _, _ := linuxHardware()

	if system.ProductUUID != nil || system.Serial != nil || system.ChassisSerial != nil {
		t.Fatalf("root-only facts = %v %v %v, want nils", system.ProductUUID, system.Serial, system.ChassisSerial)
	}
	if baseboard != nil && baseboard.Serial != nil {
		t.Fatalf("Baseboard.Serial = %v, want nil", baseboard.Serial)
	}
	if operatingSystem.MachineID != nil {
		t.Fatalf("MachineID = %v, want nil", operatingSystem.MachineID)
	}
	if system.Vendor == nil || *system.Vendor != "supermicro" {
		t.Fatalf("Vendor = %v, want the model fact the node can still read", system.Vendor)
	}
}

func TestPhysicalMACAddressesSkipsSoftwareInterfaces(t *testing.T) {
	physical := map[string]bool{"eth0": true, "eth1": true}
	addresses := map[string]string{
		"eth0":     "AA:BB:CC:DD:EE:01\n",
		"eth1":     "aa:bb:cc:dd:ee:02\n",
		"lo":       "00:00:00:00:00:00\n",
		"docker0":  "02:42:ac:11:00:02\n",
		"veth1234": "3a:2b:1c:0d:9e:8f\n",
	}
	originalDir, originalRead, originalStat := netInterfacesReadDir, netInterfaceReadFile, netInterfaceStatExists
	netInterfacesReadDir = func() ([]os.DirEntry, error) {
		entries := make([]os.DirEntry, 0, len(addresses))
		for name := range addresses {
			entries = append(entries, fakeDirEntry{name: name})
		}
		return entries, nil
	}
	netInterfaceReadFile = func(path string) ([]byte, error) {
		// The path is /sys/class/net/<name>/address; the seam keeps it simple
		// and answers by the interface name it ends with.
		name := strings.Split(strings.TrimSuffix(path, "/address"), "/")
		content, ok := addresses[name[len(name)-1]]
		if !ok {
			return nil, os.ErrNotExist
		}
		return []byte(content), nil
	}
	netInterfaceStatExists = func(path string) bool {
		name := strings.Split(strings.TrimSuffix(path, "/device"), "/")
		return physical[name[len(name)-1]]
	}
	t.Cleanup(func() {
		netInterfacesReadDir, netInterfaceReadFile, netInterfaceStatExists = originalDir, originalRead, originalStat
	})

	macs := physicalMACAddresses()

	// Lowercased, sorted, physical interfaces only.
	want := []string{"aa:bb:cc:dd:ee:01", "aa:bb:cc:dd:ee:02"}
	if len(macs) != 2 || macs[0] != want[0] || macs[1] != want[1] {
		t.Fatalf("macs = %v, want %v", macs, want)
	}
}

func TestDiskSerialsReadsNVMeAndSATAAndSkipsRemovable(t *testing.T) {
	originalNvmeDir, originalSerialRead, originalByIDDir := nvmeDirReadDir, diskSerialReadFile, diskByIDReadDir
	nvmeDirReadDir = func() ([]os.DirEntry, error) {
		return []os.DirEntry{fakeDirEntry{name: "nvme0"}, fakeDirEntry{name: "nvme1"}}, nil
	}
	diskSerialReadFile = func(path string) ([]byte, error) {
		switch {
		case strings.HasSuffix(path, "nvme0/serial"):
			return []byte("S6854000000\n"), nil
		case strings.HasSuffix(path, "nvme1/serial"):
			return []byte("S6854000001"), nil
		default:
			return nil, os.ErrNotExist
		}
	}
	diskByIDReadDir = func() ([]os.DirEntry, error) {
		return []os.DirEntry{
			fakeDirEntry{name: "ata-CT500MX500SSD1_2001E7A8F2CD"},
			fakeDirEntry{name: "ata-CT500MX500SSD1_2001E7A8F2CD-part1"},
			fakeDirEntry{name: "ata-CT500MX500SSD1_2001E7A8F2CD-part2"},
			fakeDirEntry{name: "usb-General_USB_Flash_Drive_1234567890123-0:0"},
			fakeDirEntry{name: "mmc-SC32G_0x12345678"},
			fakeDirEntry{name: "wwn-0x5002538e409a1b2c"},
		}, nil
	}
	t.Cleanup(func() {
		nvmeDirReadDir, diskSerialReadFile, diskByIDReadDir = originalNvmeDir, originalSerialRead, originalByIDDir
	})

	serials := diskSerials()

	// Sorted; the SATA serial appears once (the by-id partitions deduped);
	// the USB stick, the SD card, and the wwn name are not identity here.
	want := []string{"2001E7A8F2CD", "S6854000000", "S6854000001"}
	if len(serials) != 3 || serials[0] != want[0] || serials[1] != want[1] || serials[2] != want[2] {
		t.Fatalf("serials = %v, want %v", serials, want)
	}
}

func TestPemBodyJoinsThePayloadIntoOneOpaqueLine(t *testing.T) {
	pem := "-----BEGIN PUBLIC KEY-----\nMIIBIjANBgkq\nhkiG9w0BAQEF\n-----END PUBLIC KEY-----\n"
	if body := pemBody(pem); body != "MIIBIjANBgkqhkiG9w0BAQEF" {
		t.Fatalf("pemBody = %q", body)
	}
	if body := pemBody("not a pem"); body != "" {
		t.Fatalf("pemBody(non-pem) = %q, want empty", body)
	}
}

func TestTpmEkPublicKeyIsAnHonestAbsenceWhenTheReadFails(t *testing.T) {
	original := tpmEkRead
	tpmEkRead = func() (string, error) { return "", os.ErrNotExist }
	t.Cleanup(func() { tpmEkRead = original })

	if key := linuxTpmEkPublicKey(); key != nil {
		t.Fatalf("linuxTpmEkPublicKey() = %v, want nil", key)
	}

	// The real seam returns the PEM body it extracted, so the fake does too;
	// pemBody's own test covers the extraction.
	tpmEkRead = func() (string, error) { return "MIIBIjANBgkq", nil }
	key := linuxTpmEkPublicKey()
	if key == nil || *key != "MIIBIjANBgkq" {
		t.Fatalf("linuxTpmEkPublicKey() = %v, want the PEM body", key)
	}
}

func TestToProtobufCarriesTheIdentitySignals(t *testing.T) {
	serial := "S1234567890"
	inventory := Inventory{
		SchemaVersion: inventorySchemaVersion,
		OperatingSystem: operatingSystemIdentity{
			ID:        stringPointer("linux"),
			MachineID: stringPointer("6d1b1b6b8b5c4e2f9a0d1e2f3a4b5c6d"),
		},
		System: systemIdentity{
			Vendor:        stringPointer("supermicro"),
			ProductUUID:   stringPointer("4c4c4544-0042-3510-8054-b4c04f4e3510"),
			Serial:        &serial,
			ChassisSerial: stringPointer("C1122334455"),
		},
		Baseboard:                    &baseboardIdentity{Vendor: stringPointer("supermicro"), Serial: stringPointer("B0987654321")},
		TpmEkPublicKey:               stringPointer("MIIBIjANBgkqhkiG9w0BAQEF"),
		NetworkInterfaceMacAddresses: []string{"aa:bb:cc:dd:ee:01", "aa:bb:cc:dd:ee:02"},
		DiskSerialNumbers:            []string{"S6854000000"},
	}

	message := inventory.ToProtobuf()

	if deref(message.OperatingSystem.MachineId) != "6d1b1b6b8b5c4e2f9a0d1e2f3a4b5c6d" {
		t.Fatalf("OperatingSystem.MachineId = %v", message.OperatingSystem.MachineId)
	}
	if deref(message.System.ProductUuid) != "4c4c4544-0042-3510-8054-b4c04f4e3510" {
		t.Fatalf("System.ProductUuid = %v", message.System.ProductUuid)
	}
	if deref(message.System.Serial) != "S1234567890" {
		t.Fatalf("System.Serial = %v", message.System.Serial)
	}
	if deref(message.System.ChassisSerial) != "C1122334455" {
		t.Fatalf("System.ChassisSerial = %v", message.System.ChassisSerial)
	}
	if message.Baseboard == nil || deref(message.Baseboard.Serial) != "B0987654321" {
		t.Fatalf("Baseboard.Serial = %v", message.Baseboard)
	}
	if deref(message.TpmEkPublicKey) != "MIIBIjANBgkqhkiG9w0BAQEF" {
		t.Fatalf("TpmEkPublicKey = %v", message.TpmEkPublicKey)
	}
	if len(message.NetworkInterfaceMacAddresses) != 2 || message.NetworkInterfaceMacAddresses[0] != "aa:bb:cc:dd:ee:01" {
		t.Fatalf("NetworkInterfaceMacAddresses = %v", message.NetworkInterfaceMacAddresses)
	}
	if len(message.DiskSerialNumbers) != 1 || message.DiskSerialNumbers[0] != "S6854000000" {
		t.Fatalf("DiskSerialNumbers = %v", message.DiskSerialNumbers)
	}
	if message.SchemaVersion != inventorySchemaVersion {
		t.Fatalf("SchemaVersion = %d, want %d", message.SchemaVersion, inventorySchemaVersion)
	}
}

func TestToProtobufOmitsTheIdentitySignalsWhenAbsent(t *testing.T) {
	inventory := Inventory{
		SchemaVersion: inventorySchemaVersion,
		OperatingSystem: operatingSystemIdentity{
			ID: stringPointer("linux"),
		},
		System: systemIdentity{Vendor: stringPointer("supermicro")},
	}

	message := inventory.ToProtobuf()

	if message.OperatingSystem.MachineId != nil {
		t.Fatalf("MachineId = %v, want the honest absence", message.OperatingSystem.MachineId)
	}
	if message.System.ProductUuid != nil || message.System.Serial != nil || message.System.ChassisSerial != nil {
		t.Fatalf("DMI identity facts = %v %v %v, want absences",
			message.System.ProductUuid, message.System.Serial, message.System.ChassisSerial)
	}
	if message.TpmEkPublicKey != nil {
		t.Fatalf("TpmEkPublicKey = %v, want the honest absence", message.TpmEkPublicKey)
	}
	if len(message.NetworkInterfaceMacAddresses) != 0 || len(message.DiskSerialNumbers) != 0 {
		t.Fatalf("macs = %v serials = %v, want empty", message.NetworkInterfaceMacAddresses, message.DiskSerialNumbers)
	}
}

func TestParseAppleIdentitySignals(t *testing.T) {
	output := `{"SPHardwareDataType": [{"machine_model": "Mac16,1", "serial_number": "C02XY123ABCD", "platform_UUID": "3A61A5F6-9E2B-4E7C-8D1F-0A2B3C4D5E6F"}]}`
	serial, hardwareUUID := parseAppleIdentitySignals(output)
	if serial == nil || *serial != "C02XY123ABCD" {
		t.Fatalf("serial = %v", serial)
	}
	if hardwareUUID == nil || *hardwareUUID != "3A61A5F6-9E2B-4E7C-8D1F-0A2B3C4D5E6F" {
		t.Fatalf("hardwareUUID = %v", hardwareUUID)
	}

	missingSerial, missingUUID := parseAppleIdentitySignals(`{"SPHardwareDataType": [{"machine_model": "Mac16,1"}]}`)
	if missingSerial != nil || missingUUID != nil {
		t.Fatalf("absent facts = %v %v, want nils", missingSerial, missingUUID)
	}

	badSerial, badUUID := parseAppleIdentitySignals("not json")
	if badSerial != nil || badUUID != nil {
		t.Fatalf("bad input = %v %v, want nils", badSerial, badUUID)
	}
}

func TestTheHelpersOutputFillsTheAbsencesTheDirectReadsLeft(t *testing.T) {
	overrideDMI(t, map[string]string{"sys_vendor": "Supermicro", "product_name": "AS -4125GS-TNRT"})
	originalTpm := tpmEkRead
	tpmEkRead = func() (string, error) { return "", os.ErrNotExist } // no direct TPM read on the test machine
	t.Cleanup(func() { tpmEkRead = originalTpm })
	originalRead := machineIdentityFileRead
	machineIdentityFileRead = func(path string) ([]byte, error) {
		return []byte(`{
			"product_uuid": "4c4c4544-0042-3510-8054-b4c04f4e3510",
			"product_serial": "S1234567890",
			"board_serial": "B0987654321",
			"chassis_serial": "C1122334455",
			"tpm_ek_public_key": "MIIBIjANBgkqhkiG9w0BAQEF"
		}`), nil
	}
	t.Cleanup(func() { machineIdentityFileRead = originalRead })

	inventory := collectNodeHardwareInventory("linux", nil, nil, "/run/onprem-ai/machine-identity.json")

	if inventory.System.ProductUUID == nil || *inventory.System.ProductUUID != "4c4c4544-0042-3510-8054-b4c04f4e3510" {
		t.Fatalf("ProductUUID = %v, want the helper's value", inventory.System.ProductUUID)
	}
	if inventory.System.Serial == nil || *inventory.System.Serial != "S1234567890" {
		t.Fatalf("Serial = %v, want the helper's value", inventory.System.Serial)
	}
	if inventory.Baseboard == nil || inventory.Baseboard.Serial == nil || *inventory.Baseboard.Serial != "B0987654321" {
		t.Fatalf("Baseboard.Serial = %v, want the helper's value", inventory.Baseboard)
	}
	if inventory.TpmEkPublicKey == nil || *inventory.TpmEkPublicKey != "MIIBIjANBgkqhkiG9w0BAQEF" {
		t.Fatalf("TpmEkPublicKey = %v, want the helper's value", inventory.TpmEkPublicKey)
	}
}

func TestDirectReadsWinOverTheHelpersOutput(t *testing.T) {
	overrideDMI(t, map[string]string{"product_uuid": "direct-uuid"})
	originalRead := machineIdentityFileRead
	machineIdentityFileRead = func(path string) ([]byte, error) {
		return []byte(`{"product_uuid": "helper-uuid"}`), nil
	}
	t.Cleanup(func() { machineIdentityFileRead = originalRead })

	inventory := collectNodeHardwareInventory("linux", nil, nil, "machine-identity.json")

	if inventory.System.ProductUUID == nil || *inventory.System.ProductUUID != "direct-uuid" {
		t.Fatalf("ProductUUID = %v, want the direct read's value", inventory.System.ProductUUID)
	}
}

func TestAnAbsentOrMalformedHelperOutputLeavesTheHonestAbsences(t *testing.T) {
	overrideDMI(t, map[string]string{"sys_vendor": "Supermicro"})
	originalRead := machineIdentityFileRead
	machineIdentityFileRead = func(path string) ([]byte, error) {
		if path == "absent" {
			return nil, os.ErrNotExist
		}
		return []byte("not json"), nil
	}
	t.Cleanup(func() { machineIdentityFileRead = originalRead })

	for _, path := range []string{"absent", "malformed", ""} {
		inventory := collectNodeHardwareInventory("linux", nil, nil, path)
		if inventory.System.ProductUUID != nil {
			t.Fatalf("ProductUUID for path %q = %v, want the absence", path, inventory.System.ProductUUID)
		}
	}
}
