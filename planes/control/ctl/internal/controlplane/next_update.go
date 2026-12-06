package controlplane

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
)

// The update API: the release server names the next update of this installation
// (docs/architecture/updates.md, "The request and the answer"). This program never
// computes an update path: it sends what it knows and takes the step the answer names.

const getNextUpdatePath = "/v1/updates/get-next-update"

// StableChannel is the channel of releases without a suffix.
const StableChannel = "stable"

// NextUpdateMachine is one machine of the request. Absent facts are left out.
type NextUpdateMachine struct {
	MachineID        string `json:"machine_id,omitempty"`
	InstalledRelease string `json:"installed_release,omitempty"`
	OperatingSystem  string `json:"operating_system,omitempty"`
	Architecture     string `json:"architecture,omitempty"`
}

// NextUpdateRequest is the request body. InferenceNodes is left out (nil): this
// program on the machine cannot see the inference nodes, and the release server then
// says in its reason that they were not checked.
type NextUpdateRequest struct {
	Channel        string              `json:"channel"`
	ControlPlanes  []NextUpdateMachine `json:"control_planes"`
	InferenceNodes []NextUpdateMachine `json:"inference_nodes,omitempty"`
}

// NextUpdateReason is why the answer is not the obvious one.
type NextUpdateReason struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	DetailsURL string `json:"details_url"`
}

// NextUpdateAnswer is the release server's answer. Fields this release does not know
// are ignored (encoding/json does), as the contract asks.
type NextUpdateAnswer struct {
	NewestRelease string `json:"newest_release"`
	ControlPlanes []struct {
		MachineID   string            `json:"machine_id"`
		NextRelease *string           `json:"next_release"`
		Reason      *NextUpdateReason `json:"reason"`
	} `json:"control_planes"`
}

// ControlPlaneStep is the control plane's next release and the reason, or no release.
func (a NextUpdateAnswer) ControlPlaneStep() (string, *NextUpdateReason) {
	for _, entry := range a.ControlPlanes {
		if entry.NextRelease != nil && *entry.NextRelease != "" {
			return *entry.NextRelease, entry.Reason
		}
	}
	if len(a.ControlPlanes) > 0 {
		return "", a.ControlPlanes[0].Reason
	}
	return "", nil
}

// ChannelOfRelease is the channel a control plane follows: the suffix of the release
// it runs (rc for 5.8.0-rc.2), or stable.
func ChannelOfRelease(release string) string {
	if index := strings.Index(release, "-"); index > 0 {
		suffix := release[index+1:]
		if dot := strings.Index(suffix, "."); dot > 0 {
			return suffix[:dot]
		}
	}
	return StableChannel
}

// ThisControlPlane is this machine's entry: its id, the release it runs (empty on a
// fresh machine, then left out) and what it runs on.
func ThisControlPlane(machineID, installedRelease string) NextUpdateMachine {
	return NextUpdateMachine{
		MachineID:        machineID,
		InstalledRelease: installedRelease,
		OperatingSystem:  runtime.GOOS,
		Architecture:     runtime.GOARCH,
	}
}

// NextUpdate asks the release server for the next update.
func (d Distribution) NextUpdate(ctx context.Context, request NextUpdateRequest) (NextUpdateAnswer, error) {
	url := strings.TrimRight(d.BaseURL, "/") + getNextUpdatePath
	body, err := json.Marshal(request)
	if err != nil {
		return NextUpdateAnswer{}, err
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return NextUpdateAnswer{}, err
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	client := d.Client
	if client == nil {
		client = http.DefaultClient
	}
	response, err := client.Do(httpRequest)
	if err != nil {
		return NextUpdateAnswer{}, ExpectedLayout("next-update-unreachable", OperatorMessage{
			What:  "Could not ask the release server for the next software update; nothing was changed.",
			Cause: []string{fmt.Sprintf("%s: %v", url, err)},
			Fix:   []string{"Check this machine's network and proxy settings (onprem-ai-ctl doctor), then try again."},
		})
	}
	defer func() { _ = response.Body.Close() }()
	content, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return NextUpdateAnswer{}, ExpectedLayout("next-update-unreachable", OperatorMessage{
			What:  "Could not read the release server's answer about the next software update; nothing was changed.",
			Cause: []string{fmt.Sprintf("%s: %v", url, err)},
			Fix:   []string{"Try again in a moment."},
		})
	}
	if response.StatusCode != http.StatusOK {
		detail := strings.TrimSpace(string(content))
		if len(detail) > 500 {
			detail = detail[:500] + " [shortened]"
		}
		return NextUpdateAnswer{}, ExpectedLayout("next-update-refused", OperatorMessage{
			What:  "The release server could not name the next software update; nothing was changed.",
			Cause: []string{fmt.Sprintf("%s answered %s: %s", url, response.Status, detail)},
			Fix:   []string{"Try again in a moment.", "If it keeps failing, report this message."},
		})
	}
	var answer NextUpdateAnswer
	if err := json.Unmarshal(content, &answer); err != nil {
		return NextUpdateAnswer{}, Unexpected("next-update-unreadable", fmt.Sprintf(
			"The release server's answer about the next software update (%s) cannot be read (%v), so nothing was changed. Report this message.", url, err))
	}
	return answer, nil
}
