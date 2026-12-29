package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/errorreports"
)

const probeKey = "sk-___probe___-person-key-0123456789"

// fakeSubmittingControlPlane answers /api/auth/me for the probe key and records
// every submitted report.
type fakeSubmittingControlPlane struct {
	mutex     sync.Mutex
	submitted []map[string]any
	status    int
}

func (fake *fakeSubmittingControlPlane) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Header.Get("Authorization") != "Bearer "+probeKey {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	switch request.URL.Path {
	case "/api/auth/me":
		_, _ = writer.Write([]byte(`{"username":"___probe___-administrator"}`))
	case "/api/v1/error-reports/submit":
		var body map[string]any
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		fake.mutex.Lock()
		fake.submitted = append(fake.submitted, body)
		status := fake.status
		fake.mutex.Unlock()
		if status != 0 {
			writer.WriteHeader(status)
			_, _ = writer.Write([]byte(`{"detail":"___probe___ refusal"}`))
			return
		}
		_, _ = writer.Write([]byte(`{"error_report_id":"` + body["error_report_id"].(string) + `","stored_now":true}`))
	default:
		writer.WriteHeader(http.StatusNotFound)
	}
}

func signedInEnvironment(t *testing.T, fake *fakeSubmittingControlPlane) (controlPlaneEnvironmentValues, errorreports.Store) {
	t.Helper()
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	environment := testControlPlaneEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"login", server.URL}, environment, strings.NewReader(probeKey+"\n"), &stdout, &stderr); code != 0 {
		t.Fatalf("login failed: %s", stderr.String())
	}
	store, _ := environment.errorReports()
	return environment, store
}

func panickingWithTheKey() int {
	panic("broken invariant while sending Authorization: Bearer " + probeKey)
}

func TestADefectIsReportedToTheSignedInControlPlaneAndKeptHere(t *testing.T) {
	fake := &fakeSubmittingControlPlane{}
	environment, store := signedInEnvironment(t, fake)
	var stderr bytes.Buffer

	code := runReportingDefects("onprem-ai-ctl catalog", environment, &stderr, panickingWithTheKey)

	if code != 1 {
		t.Fatalf("a defect exits 1, got %d", code)
	}
	kept, err := store.List()
	if err != nil || len(kept) != 1 {
		t.Fatalf("one report is kept here, got %d (%v)", len(kept), err)
	}
	report := kept[0].Report
	if kept[0].Submission == nil {
		t.Fatal("the kept report records that the control plane holds it")
	}
	output := stderr.String()
	for _, want := range []string{"defect", "Report:  " + store.ArchivePath(report.ErrorReportID) + "\n", "send this file to support", "also sent to "} {
		if !strings.Contains(output, want) {
			t.Errorf("the error line names %q; got:\n%s", want, output)
		}
	}
	if len(fake.submitted) != 1 {
		t.Fatalf("one report reached the control plane, got %d", len(fake.submitted))
	}
	submitted := fake.submitted[0]
	if submitted["plane"] != "ERROR_REPORT_PLANE_CLI_CTL" || submitted["error_report_id"] != report.ErrorReportID ||
		submitted["error_code"] != "unexpected-exception" || submitted["operation"] != "onprem-ai-ctl catalog" {
		t.Errorf("the submitted report names the plane, the id, the code and the command: %v", submitted)
	}
	if !strings.HasSuffix(submitted["source_file"].(string), "error_reports_test.go") {
		t.Errorf("the source is the innermost frame of this program's own code, got %v", submitted["source_file"])
	}
	everything, _ := json.Marshal(submitted)
	for _, leaked := range [][]byte{everything, []byte(output), []byte(report.Error.Message)} {
		if bytes.Contains(leaked, []byte(probeKey)) {
			t.Fatalf("the person's key reached a report or the screen: %s", leaked)
		}
	}
	trace, _ := store.StackTrace(report.ErrorReportID)
	if strings.Contains(trace, probeKey) || !strings.Contains(trace, "panickingWithTheKey") {
		t.Errorf("the kept stack trace names the frame and never the key:\n%s", trace)
	}
}

func TestWithoutASignInTheReportIsAFileTheReportLineNames(t *testing.T) {
	environment := testControlPlaneEnvironment(t, httptest.NewServer(http.NotFoundHandler()))
	var stderr bytes.Buffer

	runReportingDefects("onprem-ai-ctl logout", environment, &stderr, panickingWithTheKey)

	store, _ := environment.errorReports()
	kept, _ := store.List()
	if len(kept) != 1 || kept[0].Submission != nil {
		t.Fatalf("one report kept and not sent, got %+v", kept)
	}
	output := stderr.String()
	archive := store.ArchivePath(kept[0].Report.ErrorReportID)
	want := "Report:  " + archive + "\n         send this file to support\nContext: unexpected-exception, "
	if !strings.Contains(output, want) || !strings.HasSuffix(output, ", "+testMachineFacts+"\n") {
		t.Errorf("the output ends with the report's file on its own line, then what to do with it; want %q at the end of:\n%s", want, output)
	}
	// A machine signed in to no control plane is the usual install: saying
	// the report was not sent there is noise.
	if strings.Contains(output, "not signed in") || strings.Contains(output, "not sent") {
		t.Errorf("the lines say the report was not sent to a control plane:\n%s", output)
	}
	if _, err := zip.OpenReader(archive); err != nil {
		t.Errorf("the file the line names is not the report's zip: %v", err)
	}
}

func TestARefusedSubmitKeepsTheReportAndNamesTheControlPlanesReason(t *testing.T) {
	fake := &fakeSubmittingControlPlane{status: http.StatusUnprocessableEntity}
	environment, store := signedInEnvironment(t, fake)
	var stderr bytes.Buffer

	runReportingDefects("onprem-ai-ctl catalog", environment, &stderr, panickingWithTheKey)

	kept, _ := store.List()
	if len(kept) != 1 || kept[0].Submission != nil {
		t.Fatalf("the report is kept and not marked sent, got %+v", kept)
	}
	if !strings.Contains(stderr.String(), "422") || !strings.Contains(stderr.String(), "___probe___ refusal") {
		t.Errorf("the line carries the control plane's status and reason:\n%s", stderr.String())
	}
}

func TestTheSameDefectAgainCountsIntoTheSameReport(t *testing.T) {
	fake := &fakeSubmittingControlPlane{}
	environment, store := signedInEnvironment(t, fake)
	var stderr bytes.Buffer

	for range 2 {
		runReportingDefects("onprem-ai-ctl catalog", environment, &stderr, panickingWithTheKey)
	}

	kept, _ := store.List()
	if len(kept) != 1 || kept[0].Report.OccurrenceCount != 2 {
		t.Fatalf("one report counting two occurrences, got %+v", kept)
	}
	if len(fake.submitted) != 2 || fake.submitted[0]["error_report_id"] != fake.submitted[1]["error_report_id"] ||
		fake.submitted[1]["occurrence_count"] != float64(2) {
		t.Errorf("the repeat is sent as the same id with its count: %v", fake.submitted)
	}
}

func TestExportWritesThePackageAsOneZipAndListShowsWhereItWent(t *testing.T) {
	fake := &fakeSubmittingControlPlane{}
	environment, store := signedInEnvironment(t, fake)
	var discard bytes.Buffer
	runReportingDefects("onprem-ai-ctl catalog", environment, &discard, panickingWithTheKey)
	kept, _ := store.List()
	errorReportID := kept[0].Report.ErrorReportID
	destination := t.TempDir()
	var stdout, stderr bytes.Buffer

	if code := run([]string{"error-reports", "export", errorReportID, destination}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("export failed: %s", stderr.String())
	}

	written := filepath.Join(destination, "error-report-"+errorReportID+".zip")
	if !strings.Contains(stdout.String(), written) {
		t.Errorf("export prints the file it wrote, got %q", stdout.String())
	}
	archive, err := zip.OpenReader(written)
	if err != nil {
		t.Fatalf("the export is a zip: %v", err)
	}
	defer func() { _ = archive.Close() }()
	var names []string
	for _, file := range archive.File {
		names = append(names, file.Name)
	}
	if strings.Join(names, ",") != "manifest.json,stack-trace.txt" {
		t.Errorf("the zip holds the manifest and the stack trace, got %v", names)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"error-reports", "export", errorReportID, destination}, environment, strings.NewReader(""), &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "already exists") {
		t.Errorf("a second export into the same place refuses to replace the file, got %d:\n%s", code, stderr.String())
	}

	stdout.Reset()
	if code := run([]string{"error-reports", "list"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("list failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), errorReportID) || !strings.Contains(stdout.String(), "sent to http") {
		t.Errorf("list names the report and where it was sent:\n%s", stdout.String())
	}
}

func TestExportOfAnUnknownIDSaysWhereToFindTheKeptOnes(t *testing.T) {
	environment := testControlPlaneEnvironment(t, httptest.NewServer(http.NotFoundHandler()))
	var stdout, stderr bytes.Buffer

	code := run([]string{"error-reports", "export", "0199e1a2-7c3d-7e4f-8a1b-2c3d4e5f6a7b"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 1 || !strings.Contains(stderr.String(), "error-reports list") {
		t.Errorf("an unknown id fails naming list, got %d:\n%s", code, stderr.String())
	}
	if _, err := os.Stat("error-report-0199e1a2-7c3d-7e4f-8a1b-2c3d4e5f6a7b.zip"); err == nil {
		t.Error("no file is written for an unknown id")
	}
}

func TestListWithNoReportSaysSoAndWhere(t *testing.T) {
	environment := testControlPlaneEnvironment(t, httptest.NewServer(http.NotFoundHandler()))
	var stdout, stderr bytes.Buffer

	if code := run([]string{"error-reports", "list"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("list failed: %s", stderr.String())
	}
	if !strings.Contains(stdout.String(), "No error report") {
		t.Errorf("an empty list says so, got %q", stdout.String())
	}
}

// TestAStartThatDidNotBecomeHealthyReportsTheServicesLogs: the report of a
// start that did not become healthy keeps what every service said, here and
// on the signed-in control plane, as many files as the route takes.
func TestAStartThatDidNotBecomeHealthyReportsTheServicesLogs(t *testing.T) {
	fake := &fakeSubmittingControlPlane{}
	environment, store := signedInEnvironment(t, fake)
	failure := &controlplane.Failure{Code: "control-plane-not-healthy", Message: "not healthy", IsExpected: true}
	failure.Diagnostics = []engine.DiagnosticFile{{Name: "services.txt", Description: "Every service.", Text: "api-gateway (unhealthy)"}}
	for number := range 20 {
		failure.Diagnostics = append(failure.Diagnostics, engine.DiagnosticFile{
			Name: fmt.Sprintf("service-s%02d.log", number), Description: "One service's log.",
			Text: fmt.Sprintf("api_key=%s\n___probe___ line of service %d\n", probeKey, number),
		})
	}

	answer := recordAndSubmit(environment, reportedFailure("onprem-ai-ctl start", failure, failure))

	kept, err := store.Get(answer.id)
	if err != nil || len(kept.Report.PackageFiles) != 22 || kept.Submission == nil {
		t.Fatalf("the report keeps the stack trace and the 21 files, and was sent: %v, %v", kept.Report.PackageFiles, err)
	}
	last, err := store.FileText(kept.Report, "service-s19.log")
	if err != nil || !strings.Contains(last, "___probe___ line of service 19") || strings.Contains(last, probeKey) {
		t.Errorf("the last service's log is kept here without the key: %q, %v", last, err)
	}
	files, _ := fake.submitted[0]["files"].([]any)
	if len(files) != 16 {
		t.Fatalf("the control plane takes 16 files of one report, sent %d", len(files))
	}
	if first := files[1].(map[string]any); first["name"] != "services.txt" || first["text"] != "api-gateway (unhealthy)" {
		t.Errorf("the list of the services follows the stack trace: %v", first)
	}
	if everything, _ := json.Marshal(fake.submitted[0]); bytes.Contains(everything, []byte(probeKey)) {
		t.Error("the key reached the control plane inside a service's log")
	}
	// 14 logs fit beside the stack trace, services.txt and the note: 7 stay here.
	notSent := files[len(files)-1].(map[string]any)
	if notSent["name"] != "files-not-sent.txt" || !strings.Contains(notSent["text"].(string), "service-s19.log: not sent") ||
		!strings.Contains(notSent["text"].(string), "onprem-ai-ctl error-reports export "+answer.id) {
		t.Errorf("the control plane's copy names the files that stayed here and how to get them: %v", notSent)
	}
	if !strings.Contains(answer.block(), "7 of its files did not fit into the control plane's copy and are only in the copy here") ||
		!strings.Contains(answer.block(), "service-s19.log") {
		t.Errorf("the command's own line says the control plane's copy is partial: %s", answer.block())
	}
}
