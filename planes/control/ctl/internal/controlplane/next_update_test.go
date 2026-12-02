package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
)

func TestTheChannelIsTheSuffixOfTheInstalledRelease(t *testing.T) {
	for release, want := range map[string]string{
		"5.7.1": StableChannel, "5.8.0-rc.2": "rc", "5.8.0-beta.1": "beta", "": StableChannel,
	} {
		if got := ChannelOfRelease(release); got != want {
			t.Errorf("ChannelOfRelease(%q) = %q, want %q", release, got, want)
		}
	}
}

func TestTheRequestNamesThisMachineAndLeavesTheInferenceNodesOut(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/v1/updates/get-next-update" {
			http.Error(writer, "unexpected", http.StatusNotFound)
			return
		}
		content, _ := io.ReadAll(request.Body)
		_ = json.Unmarshal(content, &body)
		_, _ = writer.Write([]byte(`{"newest_release": "5.9.1", "___probe___unknown": 1,
			"control_planes": [{"machine_id": "___probe___", "next_release": "5.8.3",
			"reason": {"code": "minor-release-first", "message": "5.8.3 first.", "details_url": null, "___probe___": true}}]}`))
	}))
	defer server.Close()

	answer, err := Distribution{BaseURL: server.URL}.NextUpdate(context.Background(), NextUpdateRequest{
		Channel: StableChannel, ControlPlanes: []NextUpdateMachine{ThisControlPlane("___probe___", "5.7.1")},
	})
	if err != nil {
		t.Fatal(err)
	}
	release, reason := answer.ControlPlaneStep()
	if release != "5.8.3" || reason == nil || reason.Code != "minor-release-first" {
		t.Fatalf("step %q, reason %+v: the answer's unknown fields must not refuse it", release, reason)
	}
	if _, present := body["inference_nodes"]; present {
		t.Errorf("the request names inference nodes it cannot see: %v", body)
	}
	machines, _ := body["control_planes"].([]any)
	if len(machines) != 1 {
		t.Fatalf("control_planes = %v", body["control_planes"])
	}
	machine, _ := machines[0].(map[string]any)
	if machine["machine_id"] != "___probe___" || machine["installed_release"] != "5.7.1" ||
		machine["operating_system"] != runtime.GOOS || machine["architecture"] != runtime.GOARCH {
		t.Errorf("this machine's entry = %v", machine)
	}
}

func TestAFreshMachineSendsNoIdAndNoInstalledRelease(t *testing.T) {
	content, err := json.Marshal(NextUpdateRequest{Channel: StableChannel, ControlPlanes: []NextUpdateMachine{ThisControlPlane("", "")}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(content), "machine_id") || strings.Contains(string(content), "installed_release") {
		t.Errorf("a fresh machine's request names facts it does not have: %s", content)
	}
}

func TestNoNextReleaseKeepsTheReleaseServersReason(t *testing.T) {
	var answer NextUpdateAnswer
	if err := json.Unmarshal([]byte(`{"control_planes": [{"machine_id": "a", "next_release": null,
		"reason": {"code": "inference-nodes-behind", "message": "Update the inference nodes first."}}]}`), &answer); err != nil {
		t.Fatal(err)
	}
	release, reason := answer.ControlPlaneStep()
	if release != "" || reason == nil || reason.Message != "Update the inference nodes first." {
		t.Fatalf("step %q, reason %+v", release, reason)
	}
}

func TestARefusedQuestionNamesTheAddressTheStatusAndTheDetail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "___probe___ maintenance", http.StatusServiceUnavailable)
	}))
	defer server.Close()

	_, err := Distribution{BaseURL: server.URL}.NextUpdate(context.Background(), NextUpdateRequest{Channel: StableChannel})

	var failure *Failure
	if !errors.As(err, &failure) || !failure.IsExpected {
		t.Fatalf("want an expected failure, got %v", err)
	}
	for _, want := range []string{server.URL + "/v1/updates/get-next-update", "503", "___probe___ maintenance", "nothing was changed"} {
		if !strings.Contains(failure.Error(), want) {
			t.Errorf("the failure lacks %q:\n%s", want, failure.Error())
		}
	}
}
