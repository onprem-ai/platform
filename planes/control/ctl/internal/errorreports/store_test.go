package errorreports

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestTheReportsAreKeptInThePersonsOwnStateDirectory(t *testing.T) {
	getenv := func(values map[string]string) func(string) string {
		return func(name string) string { return values[name] }
	}
	cases := []struct {
		goos, want  string
		environment map[string]string
	}{
		{"linux", "/home/p/.local/state/onprem-ai/error-reports", nil},
		{"linux", "/state/onprem-ai/error-reports", map[string]string{"XDG_STATE_HOME": "/state"}},
		{"linux", "/home/p/.local/state/onprem-ai/error-reports", map[string]string{"XDG_STATE_HOME": "relative"}},
		{"darwin", "/home/p/Library/Application Support/onprem-ai/error-reports", nil},
	}
	for _, c := range cases {
		if got := DefaultDirectory(c.goos, getenv(c.environment), "/home/p"); got != c.want {
			t.Errorf("%s %v: got %s, want %s", c.goos, c.environment, got, c.want)
		}
	}
}

func TestRedactionRemovesTheSecretShapesAndKeepsTheRest(t *testing.T) {
	text := "POST https://10.0.4.10:3443/api/v1/x?signature=abc failed: Authorization: Bearer sk-secret " +
		"api_key=sk-other password='hunter2' -----BEGIN PRIVATE KEY-----\nMIIE\n-----END PRIVATE KEY----- " +
		"https://user:pass@10.0.4.10/ HTTP://user:p@@ss@w0rd@10.0.4.11/ status=500"
	redacted := RedactText(text, MessageLimit)
	for _, secret := range []string{"sk-secret", "sk-other", "hunter2", "MIIE", "signature=abc", "user:pass", "w0rd"} {
		if strings.Contains(redacted, secret) {
			t.Errorf("%q survived: %s", secret, redacted)
		}
	}
	for _, kept := range []string{"https://10.0.4.10:3443/api/v1/x", "failed", "status=500", "10.0.4.11"} {
		if !strings.Contains(redacted, kept) {
			t.Errorf("the non-secret %q was lost: %s", kept, redacted)
		}
	}
}

func TestALongTextIsCroppedAndSaysSo(t *testing.T) {
	cropped := Crop(strings.Repeat("é", 100), 50)
	if len(cropped) > 50 || !strings.HasSuffix(cropped, "[shortened]") {
		t.Errorf("cropped to 50 bytes and marked, got %d bytes: %q", len(cropped), cropped)
	}
	if Crop("short", 50) != "short" {
		t.Error("a short text is kept whole")
	}
}

func TestADifferentFailureOrAnOldOneOpensANewReport(t *testing.T) {
	store := Store{Directory: t.TempDir()}
	first := Failure{Operation: "onprem-ai-ctl catalog", ExceptionClassName: "string", SourceFile: "a.go", SourceLine: 1}
	now := time.Date(2026, 10, 13, 10, 0, 0, 0, time.UTC)

	one, _ := store.Record(first, now)
	other := first
	other.SourceLine = 2
	two, _ := store.Record(other, now.Add(time.Second))
	three, _ := store.Record(first, now.Add(2*time.Minute))

	if one.ErrorReportID == two.ErrorReportID || one.ErrorReportID == three.ErrorReportID {
		t.Errorf("another source line, or the same failure past a minute, opens a new report: %s %s %s",
			one.ErrorReportID, two.ErrorReportID, three.ErrorReportID)
	}
}

// TestAReportKeepsItsFurtherFilesRedactedAndBounded: the services' logs of a
// failed start are kept in the package, listed in its manifest, without the
// secrets a log can hold, and a long one keeps its end.
func TestAReportKeepsItsFurtherFilesRedactedAndBounded(t *testing.T) {
	store := Store{Directory: t.TempDir()}
	long := strings.Repeat("___probe___ an early line\n", FileLimit/20) + "___probe___ the last line\n"
	report, err := store.Record(Failure{
		Operation: "onprem-ai-ctl start", Message: "not healthy",
		Files: []File{
			{Name: "service-backend.log", Description: "The backend's log.", Text: "starting\npassword=hunter2 ___probe___ kept\n"},
			{Name: "service-postgres.log", Description: "The database's log.", Text: long},
			{Name: "../outside.log", Description: "A name that leaves the package.", Text: "x"},
			{Name: "manifest.json", Description: "The package's own index.", Text: "x"},
		},
	}, time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, file := range report.PackageFiles {
		paths = append(paths, file.Path)
	}
	if want := "stack-trace.txt service-backend.log service-postgres.log files-left-out.txt"; strings.Join(paths, " ") != want {
		t.Fatalf("the package's files: got %v, want %s", paths, want)
	}
	backend, err := store.FileText(report, "service-backend.log")
	if err != nil || strings.Contains(backend, "hunter2") || !strings.Contains(backend, "___probe___ kept") {
		t.Errorf("the backend's log is kept without its secret: %q, %v", backend, err)
	}
	postgres, err := store.FileText(report, "service-postgres.log")
	if err != nil || len(postgres) > FileLimit || !strings.HasPrefix(postgres, "[shortened") ||
		!strings.HasSuffix(postgres, "___probe___ the last line\n") {
		t.Errorf("a long log keeps its end and says its start is left out: %d bytes, starts %q, %v", len(postgres), postgres[:min(len(postgres), 60)], err)
	}
	if _, err := store.FileText(report, "../outside.log"); err == nil {
		t.Error("a file the manifest does not list was read")
	}
	leftOut, err := store.FileText(report, "files-left-out.txt")
	if err != nil || !strings.Contains(leftOut, `"../outside.log": the name is not one a package file may have`) ||
		!strings.Contains(leftOut, `"manifest.json": the name is not one`) {
		t.Errorf("each refused file is named with the reason: %q, %v", leftOut, err)
	}
	kept, err := store.Get(report.ErrorReportID)
	if err != nil || len(kept.Report.PackageFiles) != 4 {
		t.Errorf("the manifest lists the four files: %v, %v", kept.Report.PackageFiles, err)
	}
}

// TestOnlyTheNewestReportsKeepTheirLogFiles: a failure that repeats for days
// must not fill the disk. The newest KeptLogPackages reports keep their
// further files; an older one keeps its manifest and stack trace and names
// every file it no longer holds. A report without further files is left alone.
func TestOnlyTheNewestReportsKeepTheirLogFiles(t *testing.T) {
	store := Store{Directory: t.TempDir()}
	start := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	plain, err := store.Record(Failure{Operation: "onprem-ai-ctl catalog", Message: "no files"}, start)
	if err != nil {
		t.Fatal(err)
	}
	var withFiles []Report
	for round := range KeptLogPackages + 2 {
		report, err := store.Record(Failure{
			Operation: "onprem-ai-ctl start", Message: "not healthy", StackTrace: "___probe___ trace",
			Files: []File{{Name: "service-backend.log", Description: "The backend's log.", Text: "___probe___ log line\n"}},
		}, start.Add(time.Duration(round+1)*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		withFiles = append(withFiles, report)
	}
	for index, report := range withFiles {
		kept, err := store.Get(report.ErrorReportID)
		if err != nil {
			t.Fatal(err)
		}
		_, logErr := store.FileText(kept.Report, "service-backend.log")
		if trace, err := store.StackTrace(report.ErrorReportID); err != nil || trace != "___probe___ trace" {
			t.Errorf("report %d keeps its stack trace: %q, %v", index, trace, err)
		}
		if newest := index >= 2; newest {
			if logErr != nil {
				t.Errorf("report %d is among the newest %d and keeps its log: %v", index, KeptLogPackages, logErr)
			}
			continue
		}
		if logErr == nil {
			t.Errorf("report %d is older than the newest %d and still holds its log", index, KeptLogPackages)
		}
		leftOut, err := store.FileText(kept.Report, "files-left-out.txt")
		if err != nil || !strings.Contains(leftOut, "service-backend.log: removed, because only the newest 5 error reports keep their log files") {
			t.Errorf("report %d names the removed log and why: %q, %v", index, leftOut, err)
		}
	}
	if kept, err := store.Get(plain.ErrorReportID); err != nil || len(kept.Report.PackageFiles) != 1 {
		t.Errorf("a report without further files is left as it was: %v, %v", kept.Report.PackageFiles, err)
	}
}

// TestAFailureWithFilesOpensItsOwnReport: the services' logs describe this
// start, so a repeat within the coalescing window keeps its own.
func TestAFailureWithFilesOpensItsOwnReport(t *testing.T) {
	store := Store{Directory: t.TempDir()}
	failure := Failure{Operation: "onprem-ai-ctl start", Message: "not healthy",
		Files: []File{{Name: "services.txt", Description: "The services.", Text: "___probe___"}}}
	now := time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC)
	first, errFirst := store.Record(failure, now)
	second, errSecond := store.Record(failure, now.Add(time.Second))
	if errFirst != nil || errSecond != nil || first.ErrorReportID == second.ErrorReportID {
		t.Errorf("two failed starts within a minute keep two reports: %s %s, %v %v", first.ErrorReportID, second.ErrorReportID, errFirst, errSecond)
	}
}

// TestAReportNamesTheFilesOverItsLimit: files past MaximumFiles are not kept,
// and the package says which.
func TestAReportNamesTheFilesOverItsLimit(t *testing.T) {
	store := Store{Directory: t.TempDir()}
	var files []File
	for index := range MaximumFiles + 2 {
		files = append(files, File{Name: fmt.Sprintf("service-%02d.log", index), Description: "A log.", Text: "x"})
	}
	report, err := store.Record(Failure{Operation: "onprem-ai-ctl start", Files: files}, time.Date(2026, 11, 22, 10, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	leftOut, err := store.FileText(report, "files-left-out.txt")
	want := fmt.Sprintf("service-%02d.log: a report keeps at most %d further files\nservice-%02d.log: a report keeps at most %d further files\n",
		MaximumFiles, MaximumFiles, MaximumFiles+1, MaximumFiles)
	if err != nil || leftOut != want {
		t.Errorf("the two files over the limit are named:\n got %q\nwant %q (%v)", leftOut, want, err)
	}
	if len(report.PackageFiles) != MaximumFiles+2 {
		t.Errorf("the stack trace, %d files and the left-out list: got %d", MaximumFiles, len(report.PackageFiles))
	}
}

// The archive a message names holds the package as it is: a repeat counted
// into the report rewrites it, and an expected refusal keeps its own code.
func TestTheArchiveFollowsThePackage(t *testing.T) {
	store := Store{Directory: t.TempDir()}
	failure := Failure{Domain: "control-plane-install", Operation: "onprem-ai-ctl install", Code: "semanage-missing",
		ExceptionClassName: "semanage-missing", Message: "semanage is not installed", StackTrace: "install failed"}
	now := time.Date(2026, 12, 29, 9, 0, 0, 0, time.UTC)
	report, err := store.Record(failure, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Record(failure, now.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	archive, err := zip.OpenReader(store.ArchivePath(report.ErrorReportID))
	if err != nil {
		t.Fatalf("the archive was not written: %v", err)
	}
	defer func() { _ = archive.Close() }()
	var manifest Report
	for _, file := range archive.File {
		if file.Name != manifestFile {
			continue
		}
		reader, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		if err := json.NewDecoder(reader).Decode(&manifest); err != nil {
			t.Fatal(err)
		}
		_ = reader.Close()
	}
	if manifest.OccurrenceCount != 2 || manifest.Error.Code != "semanage-missing" {
		t.Errorf("the archive's manifest says %d occurrences with code %q, want 2 and semanage-missing", manifest.OccurrenceCount, manifest.Error.Code)
	}
	if kept, err := store.List(); err != nil || len(kept) != 1 {
		t.Errorf("the archive beside the reports is not listed as a report: %d (%v)", len(kept), err)
	}
}
