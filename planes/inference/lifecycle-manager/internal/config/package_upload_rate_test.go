package config

import (
	"strings"
	"testing"
)

func TestThePackageUploadRateDefaultsAndHasAFloor(t *testing.T) {
	settings, err := Load(emptyEnv)
	if err != nil {
		t.Fatal(err)
	}
	if settings.ErrorReportPackageUploadBytesPerSecond != 2_000_000 {
		t.Fatalf("default = %d, want 2000000", settings.ErrorReportPackageUploadBytesPerSecond)
	}

	settings, err = Load(func(name string) string {
		if name == "ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND" {
			return "500000"
		}
		return ""
	})
	if err != nil || settings.ErrorReportPackageUploadBytesPerSecond != 500_000 {
		t.Fatalf("Load() = %d, %v; want 500000", settings.ErrorReportPackageUploadBytesPerSecond, err)
	}

	// No "off" and no "unlimited": a package that never leaves the node is
	// lost with it, so 0 and anything below the floor are refused by name.
	for _, value := range []string{"0", "99999", "-1", "fast"} {
		_, err := Load(func(name string) string {
			if name == "ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND" {
				return value
			}
			return ""
		})
		if err == nil || !strings.Contains(err.Error(), "ERROR_REPORT_PACKAGE_UPLOAD_BYTES_PER_SECOND") {
			t.Fatalf("Load(%q) error = %v, want a refusal naming the setting", value, err)
		}
	}
}
