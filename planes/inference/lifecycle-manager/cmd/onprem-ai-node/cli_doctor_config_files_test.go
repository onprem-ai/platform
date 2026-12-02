package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSettingsFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(root, "etc", "onprem-ai", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestDoctorReportsBothSettingsFilesAndWhatTheNewOneShadows(t *testing.T) {
	root := t.TempDir()
	writeSettingsFiles(t, root, map[string]string{
		"inference-node.env":        "HTTPS_PROXY=http://___probe___secret@10.0.0.8:3128\nDISPLAY=older\nONLY_OLDER=1\n",
		"inference-node/config.env": "HTTPS_PROXY=http://10.0.0.9:3128\nDISPLAY=new\nONLY_NEW=1\n",
	})
	row := doctorConfigFilesOf("linux", root)
	if row.State != doctorConfigFilesBoth {
		t.Fatalf("state = %q, want both", row.State)
	}
	if strings.Join(row.ShadowedNames, ",") != "DISPLAY,HTTPS_PROXY" {
		t.Fatalf("shadowed names = %v, want the names both files set, sorted", row.ShadowedNames)
	}
	text := strings.Join(doctorConfigFilesLines(row), "\n")
	for _, want := range []string{"/etc/onprem-ai/inference-node/config.env", "/etc/onprem-ai/inference-node.env",
		"The older file's value is ignored for: DISPLAY, HTTPS_PROXY", "Cause:", "Fix:",
		"sudo rm /etc/onprem-ai/inference-node.env", "sudo systemctl restart onprem-ai-inference-node"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the finding lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "___probe___secret") || strings.Contains(text, "ONLY_") {
		t.Fatalf("the finding must name shadowed names only, never values or unshadowed names:\n%s", text)
	}
}

func TestDoctorReportsARedirectWhenOnlyTheOlderFileExists(t *testing.T) {
	root := t.TempDir()
	writeSettingsFiles(t, root, map[string]string{"inference-node.env": "A=1\n"})
	row := doctorConfigFilesOf("linux", root)
	if row.State != doctorConfigFilesRedirect || row.Finding == nil {
		t.Fatalf("row = %+v, want a redirect finding", row)
	}
	text := strings.Join(doctorConfigFilesLines(row), "\n")
	for _, want := range []string{"/etc/onprem-ai/inference-node/config.env", "redirect",
		"sudo install -D -m 0600 /etc/onprem-ai/inference-node.env /etc/onprem-ai/inference-node/config.env"} {
		if !strings.Contains(text, want) {
			t.Fatalf("the finding lacks %q:\n%s", want, text)
		}
	}
}

func TestDoctorHasNoFindingForTheNewFileAloneNorOnMacOS(t *testing.T) {
	root := t.TempDir()
	writeSettingsFiles(t, root, map[string]string{"inference-node/config.env": "A=1\n"})
	if row := doctorConfigFilesOf("linux", root); row.State != doctorConfigFilesCurrent || row.Finding != nil {
		t.Fatalf("row = %+v, want the new file alone to be fine", row)
	}
	if row := doctorConfigFilesOf("linux", t.TempDir()); row.State != doctorConfigFilesNone || row.Finding != nil {
		t.Fatalf("row = %+v, want no finding without any file", row)
	}
	if row := doctorConfigFilesOf("darwin", root); row.Finding != nil || row.LegacyPath != "" {
		t.Fatalf("macOS has one place and no finding: %+v", row)
	}
}
