package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
)

// The release an install installs. Nobody names it: a program installs
// itself, and only itself (docs/architecture/installation.md). These tests
// build the release server's published manifests for each case and read
// which release the program installed from the record it wrote and the
// program it placed.

// installedOn is what an install left on the test machine: the release of
// its record and the program it placed.
func installedOn(t *testing.T, root string) (release, program string) {
	t.Helper()
	record, err := controlplane.InstalledRelease(controlplane.Machine{Root: root}, controlplane.Layout{Directory: "/opt/onprem-ai/control-plane"})
	if err != nil {
		t.Fatal(err)
	}
	placed, _ := os.ReadFile(filepath.Join(root, "/opt/onprem-ai/control-plane/bin/onprem-ai-ctl"))
	return record.Release, string(placed)
}

// publishedDigest is the digest the release server publishes for a release.
func publishedDigest(files map[string][]byte, release string) string {
	return sha(files[manifestKey(release)])
}

func TestANewMachineGetsOneOfTheProgramsTwoReleases(t *testing.T) {
	const candidate, stable = "4.5.0-rc.2", "4.5.0"
	candidateFiles := releaseFiles(candidate)
	// The stable release promoted from this candidate: the candidate's file
	// bytes under the stable name.
	promotedFromThisCandidate := releaseFilesOfBuild(stable, candidate)
	// The stable release promoted from a later candidate: another build.
	promotedFromAnotherCandidate := releaseFilesOfBuild(stable, "4.5.0-rc.3")

	for name, scenario := range map[string]struct {
		programCandidate string
		published        []map[string][]byte
		digest           string
		wantRelease      string
		wantProgram      string
	}{
		"the candidate's digest": {
			candidate, []map[string][]byte{candidateFiles, promotedFromThisCandidate}, publishedDigest(candidateFiles, candidate),
			candidate, "onprem-ai-ctl " + candidate,
		},
		"the stable release's digest": {
			candidate, []map[string][]byte{candidateFiles, promotedFromThisCandidate}, publishedDigest(promotedFromThisCandidate, stable),
			stable, "onprem-ai-ctl " + candidate,
		},
		"the stable release's digest, the candidate no longer published": {
			candidate, []map[string][]byte{promotedFromThisCandidate}, publishedDigest(promotedFromThisCandidate, stable),
			stable, "onprem-ai-ctl " + candidate,
		},
		"the candidate's digest on a mirror without digest files": {
			candidate, []map[string][]byte{withoutDigestFiles(candidateFiles), withoutDigestFiles(promotedFromThisCandidate)}, publishedDigest(candidateFiles, candidate),
			candidate, "onprem-ai-ctl " + candidate,
		},
		"the stable release's digest on a mirror without digest files": {
			candidate, []map[string][]byte{withoutDigestFiles(candidateFiles), withoutDigestFiles(promotedFromThisCandidate)}, publishedDigest(promotedFromThisCandidate, stable),
			stable, "onprem-ai-ctl " + candidate,
		},
		"no digest, only the candidate is published": {
			candidate, []map[string][]byte{candidateFiles}, "",
			candidate, "onprem-ai-ctl " + candidate,
		},
		"no digest, both are published and the stable release was promoted from this candidate": {
			candidate, []map[string][]byte{candidateFiles, promotedFromThisCandidate}, "",
			stable, "onprem-ai-ctl " + candidate,
		},
		"no digest, both are published and the stable release was promoted from another candidate": {
			candidate, []map[string][]byte{candidateFiles, promotedFromAnotherCandidate}, "",
			candidate, "onprem-ai-ctl " + candidate,
		},
		"a development build knows only its stable release name": {
			"", []map[string][]byte{candidateFiles, promotedFromThisCandidate}, "",
			stable, "onprem-ai-ctl " + candidate,
		},
		"a development build with the stable release's digest": {
			"", []map[string][]byte{promotedFromThisCandidate}, publishedDigest(promotedFromThisCandidate, stable),
			stable, "onprem-ai-ctl " + candidate,
		},
	} {
		t.Run(name, func(t *testing.T) {
			programIs(t, stable, scenario.programCandidate)
			server := distributionServingFiles(t, scenario.published...)
			environment, _, root := machineCommandEnvironment(t, server)
			args := []string{"install"}
			if scenario.digest != "" {
				args = append(args, "--release-manifest-sha256", scenario.digest)
			}
			var stdout, stderr bytes.Buffer

			if code := run(args, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
				t.Fatalf("exit %d\n%s", code, stderr.String())
			}

			release, program := installedOn(t, root)
			if release != scenario.wantRelease || program != scenario.wantProgram {
				t.Errorf("installed release %q with the program %q, want %q with %q", release, program, scenario.wantRelease, scenario.wantProgram)
			}
			if !strings.Contains(stdout.String(), "The control plane "+scenario.wantRelease+" is running") {
				t.Errorf("the closing line does not name the release:\n%s", stdout.String())
			}
		})
	}
}

func TestANewMachineIsRefusedWhenTheReleaseIsNotOneOfTheProgramsTwo(t *testing.T) {
	const candidate, stable = "4.5.0-rc.2", "4.5.0"
	candidateFiles := releaseFiles(candidate)
	promotedFromAnotherCandidate := releaseFilesOfBuild(stable, "4.5.0-rc.3")
	foreign := releaseFiles("4.6.0")

	for name, scenario := range map[string]struct {
		programCandidate string
		published        []map[string][]byte
		digest           string
		code             string
		want             []string
	}{
		"the digest of another release": {
			candidate, []map[string][]byte{candidateFiles, foreign}, publishedDigest(foreign, "4.6.0"),
			"release-manifest-of-another-release",
			[]string{"installs only its release candidate 4.5.0-rc.2 or its stable release 4.5.0", publishedDigest(foreign, "4.6.0"),
				"Run the one-line installer again", "curl -fsSL https://get.onprem.ai/control-plane | sh"},
		},
		"the stable release's digest, but another candidate was promoted": {
			candidate, []map[string][]byte{candidateFiles, promotedFromAnotherCandidate}, publishedDigest(promotedFromAnotherCandidate, stable),
			"stable-release-of-another-build",
			[]string{"This program is not the program of release 4.5.0", "was not promoted from this program's release candidate 4.5.0-rc.2",
				"Run the one-line installer again"},
		},
		"a development build with a candidate's digest": {
			"", []map[string][]byte{candidateFiles}, publishedDigest(candidateFiles, candidate),
			"release-manifest-of-another-release",
			[]string{"installs only release 4.5.0", "Run the one-line installer again"},
		},
		"no digest, the stable release is published and the candidate no longer": {
			candidate, []map[string][]byte{releaseFilesOfBuild(stable, candidate)}, "",
			"stable-release-not-shown-as-this-build",
			[]string{"cannot show that release 4.5.0 is its own build", "built as release candidate 4.5.0-rc.2",
				"Run the one-line installer", "curl -fsSL https://get.onprem.ai/control-plane | sh"},
		},
		"no digest and neither release is published": {
			candidate, []map[string][]byte{foreign}, "",
			"release-not-published",
			[]string{"The release of this program is not published", "its release candidate 4.5.0-rc.2 or its stable release 4.5.0",
				"Run the one-line installer again"},
		},
		"a development build whose stable release is not published": {
			"", []map[string][]byte{candidateFiles}, "",
			"release-not-published",
			[]string{"installs only release 4.5.0", "Run the one-line installer again"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			programIs(t, stable, scenario.programCandidate)
			server := distributionServingFiles(t, scenario.published...)
			environment, docker, root := machineCommandEnvironment(t, server)
			args := []string{"install"}
			if scenario.digest != "" {
				args = append(args, "--release-manifest-sha256", scenario.digest)
			}
			var stdout, stderr bytes.Buffer

			code := run(args, environment, strings.NewReader(""), &stdout, &stderr)

			if code != 1 || len(docker.Calls) != 0 {
				t.Fatalf("exit %d, docker ran %v; want the refusal before anything runs\n%s", code, docker.Calls, stderr.String())
			}
			// An expected refusal: the message names the next step in the
			// project's layout, and the file of its error report.
			if !assertPrintedMessageLayout(t, stderr.String()) {
				t.Errorf("an expected refusal names no error report file:\n%s", stderr.String())
			}
			for _, want := range append(scenario.want, "Nothing was changed.") {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("the refusal lacks %q:\n%s", want, stderr.String())
				}
			}
			if release, _ := installedOn(t, root); release != "" {
				t.Errorf("the refused install recorded release %q", release)
			}
			if _, err := os.Stat(configFileOf(root)); err == nil {
				t.Error("the refused install left a config file")
			}
		})
	}
}

// withoutDigestFiles are a release's files as a mirror carries them that
// copies the manifests and the components only.
func withoutDigestFiles(files map[string][]byte) map[string][]byte {
	copied := map[string][]byte{}
	for key, body := range files {
		if !strings.HasSuffix(key, ".sha256") {
			copied[key] = body
		}
	}
	return copied
}

// TestOnlyAMissingFileMeansNotPublished: the release server's answer "no such
// file" (404) means the release is not published. Any other failed answer
// stops the install with the download's own error, so a release server that
// refuses or fails is never read as "the release does not exist".
func TestOnlyAMissingFileMeansNotPublished(t *testing.T) {
	programIs(t, "4.5.0", "4.5.0-rc.2")
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "___probe___ access denied", http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	for _, digest := range []string{"", strings.Repeat("0", 64)} {
		environment, docker, _ := machineCommandEnvironment(t, server)
		args := []string{"install"}
		if digest != "" {
			args = append(args, "--release-manifest-sha256", digest)
		}
		var stdout, stderr bytes.Buffer

		code := run(args, environment, strings.NewReader(""), &stdout, &stderr)

		if code != 1 || len(docker.Calls) != 0 {
			t.Fatalf("exit %d, docker ran %v", code, docker.Calls)
		}
		for _, want := range []string{"403 Forbidden", "___probe___ access denied"} {
			if !strings.Contains(stderr.String(), want) {
				t.Errorf("the error lacks the release server's answer %q:\n%s", want, stderr.String())
			}
		}
		if strings.Contains(stderr.String(), "not published") {
			t.Errorf("a refused download was read as a release that is not published:\n%s", stderr.String())
		}
	}
}

// TestAProgramOfAnotherBuildRefusesTheRecordedRelease: a machine records the
// exact release it runs. A program of the same version number that was built
// as another release candidate is another build: it refuses, with the two
// names, and names the one-line installer, which downloads the recorded
// release's own program.
func TestAProgramOfAnotherBuildRefusesTheRecordedRelease(t *testing.T) {
	const recorded, stable = "4.5.0-rc.1", "4.5.0"
	for name, programCandidate := range map[string]string{
		"a later candidate":   "4.5.0-rc.2",
		"a development build": "",
	} {
		t.Run(name, func(t *testing.T) {
			programIs(t, stable, recorded)
			server := distributionServingFiles(t, releaseFiles(recorded), releaseFiles("4.5.0-rc.2"))
			environment, docker, root := machineCommandEnvironment(t, server)
			var stdout, stderr bytes.Buffer
			if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
				t.Fatalf("install of %s: %s", recorded, stderr.String())
			}
			programIs(t, stable, programCandidate)
			docker.Reset()
			stderr.Reset()

			code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

			if code != 1 || len(docker.Calls) != 0 {
				t.Fatalf("exit %d, docker ran %v: another build installed over %s", code, docker.Calls, recorded)
			}
			if !assertPrintedMessageLayout(t, stderr.String()) {
				t.Errorf("an expected refusal names no error report file:\n%s", stderr.String())
			}
			wantNames := "installs only release 4.5.0"
			if programCandidate != "" {
				wantNames = "installs only its release candidate " + programCandidate + " or its stable release 4.5.0"
			}
			for _, want := range []string{"written by release " + recorded, wantNames, "Nothing was changed.",
				"Run the one-line installer, it downloads the program of release " + recorded} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("the refusal lacks %q:\n%s", want, stderr.String())
				}
			}
			if release, _ := installedOn(t, root); release != recorded {
				t.Errorf("the refused install changed the record to %q", release)
			}
		})
	}
}

// TestInstallingAgainKeepsTheRecordedCandidateAfterItsPromotion: the machine
// records the release candidate it was installed as. After that candidate is
// promoted, an install still puts the recorded release back: an install never
// changes the release, also not to the stable release of the same build.
func TestInstallingAgainKeepsTheRecordedCandidateAfterItsPromotion(t *testing.T) {
	const candidate, stable = "4.5.0-rc.2", "4.5.0"
	programIs(t, stable, candidate)
	environment, _, root := machineCommandEnvironment(t, distributionServingFiles(t, releaseFiles(candidate)))
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("first install: %s", stderr.String())
	}
	if release, _ := installedOn(t, root); release != candidate {
		t.Fatalf("the first install recorded %q, want %q", release, candidate)
	}
	// The candidate is promoted. The machine downloads from the same place.
	promoted := distributionServingFiles(t, releaseFiles(candidate), releaseFilesOfBuild(stable, candidate))
	editConfigFile(t, root, func(content string) string {
		return strings.ReplaceAll(content, environment.machine.distribution, promoted.URL)
	})
	environment.machine.distribution = promoted.URL
	stdout.Reset()

	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("installing again: %s", stderr.String())
	}

	if release, _ := installedOn(t, root); release != candidate {
		t.Errorf("installing again moved the machine to %q", release)
	}
	if !strings.Contains(stdout.String(), "The control plane "+candidate+" is running") {
		t.Errorf("the repair names the release it put back:\n%s", stdout.String())
	}
}

// TestTheProgramOfAnotherVersionRefusesTheMachineAndNamesTheUpdate: on a
// machine that records a release of another version, the install changes
// nothing and names the update, the only way to another release.
func TestTheProgramOfAnotherVersionRefusesTheMachineAndNamesTheUpdate(t *testing.T) {
	server := distributionServingReleases(t, "4.5.1", "4.5.0", "4.5.1")
	environment, docker, root := machineCommandEnvironment(t, server)
	var stdout, stderr bytes.Buffer
	if code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("install of 4.5.0: %s", stderr.String())
	}
	programVersion = "4.5.1"
	docker.Reset()
	stderr.Reset()

	code := run([]string{"install"}, environment, strings.NewReader(""), &stdout, &stderr)

	if code != 1 || len(docker.Calls) != 0 {
		t.Fatalf("exit %d, docker ran %v: a 4.5.1 program installed over the data 4.5.0 wrote", code, docker.Calls)
	}
	if !assertPrintedMessageLayout(t, stderr.String()) {
		t.Errorf("an expected refusal names no error report file:\n%s", stderr.String())
	}
	for _, want := range []string{"written by release 4.5.0", "the program of version 4.5.1", "An install never changes the release",
		"sudo onprem-ai-ctl update", "Nothing was changed."} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("the refusal lacks %q:\n%s", want, stderr.String())
		}
	}
	if strings.Contains(stderr.String(), "control-plane/v4.5.1") {
		t.Errorf("the refusal names an install of another release:\n%s", stderr.String())
	}
	if release, _ := installedOn(t, root); release != "4.5.0" {
		t.Errorf("the refused install changed the record to %q", release)
	}
}
