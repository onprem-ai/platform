package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/updater"
)

// releaseServer publishes manifests by release: each with its files, and
// the digest beside it. A release missing from the map answers 404.
func releaseServer(t *testing.T, filesByRelease map[string]string) *updater.Executor {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for release, fileDigest := range filesByRelease {
			body, _ := json.Marshal(map[string]any{"release": release, "version": release, "tag": "v" + release,
				"files": []map[string]any{{"component": "inference-node", "target": "linux-amd64", "file": "node.tar.gz", "sha256": fileDigest, "size": 1}}})
			switch {
			case strings.HasSuffix(r.URL.Path, "/v"+release+"/manifest.json"):
				_, _ = w.Write(body)
				return
			case strings.HasSuffix(r.URL.Path, "/v"+release+"/manifest.json.sha256"):
				_, _ = fmt.Fprintf(w, "%s  manifest.json\n", sha(body))
				return
			}
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	return &updater.Executor{SoftwareReleaseURL: server.URL, InstallRoot: t.TempDir(), CacheDirectory: t.TempDir()}
}

// TestTheProgramInstallsOnlyItsOwnRelease: --release names one of the
// program's two names or is refused before anything is downloaded; without
// it, a candidate's program takes the stable release only when the release
// server publishes the stable release as the candidate's build.
func TestTheProgramInstallsOnlyItsOwnRelease(t *testing.T) {
	program := programRelease{stable: "3.2.0", candidate: "3.2.0-rc.2"}
	promoted := releaseServer(t, map[string]string{"3.2.0-rc.2": strings.Repeat("a", 64), "3.2.0": strings.Repeat("a", 64)})
	notPromoted := releaseServer(t, map[string]string{"3.2.0-rc.2": strings.Repeat("a", 64)})
	otherBuild := releaseServer(t, map[string]string{"3.2.0-rc.2": strings.Repeat("a", 64), "3.2.0": strings.Repeat("b", 64)})
	cases := []struct {
		name     string
		executor *updater.Executor
		program  programRelease
		flag     string
		want     string
	}{
		{"the installer names the candidate", notPromoted, program, "3.2.0-rc.2", "3.2.0-rc.2"},
		{"the installer names the stable release", promoted, program, "3.2.0", "3.2.0"},
		{"by hand, promoted", promoted, program, "", "3.2.0"},
		{"by hand, not promoted yet", notPromoted, program, "", "3.2.0-rc.2"},
		{"by hand, the stable release is another build", otherBuild, program, "", "3.2.0-rc.2"},
		{"by hand, a development build", notPromoted, programRelease{stable: "3.2.0"}, "", "3.2.0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			release, err := releaseOfThisProgram(context.Background(), c.executor, c.program, c.flag, io.Discard)
			if err != nil || release.Exact() != c.want {
				t.Fatalf("release %q, error %v; want %s", release.Exact(), err, c.want)
			}
		})
	}
	for _, other := range []string{"3.3.0", "3.1.0", "3.2.0-rc.1"} {
		_, err := releaseOfThisProgram(context.Background(), notPromoted, program, other, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "does not install release "+other) ||
			!strings.Contains(err.Error(), "its release candidate 3.2.0-rc.2 or its stable release 3.2.0") ||
			!strings.Contains(err.Error(), "https://get.onprem.ai/node/v"+other+" | sh") {
			t.Fatalf("--release %s: %v", other, err)
		}
	}
}
