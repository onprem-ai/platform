// The control-plane policy: what lets the control plane's update-sidecar
// start one kind of container, the update-job, and nothing else.
//
// The inference-node policy forwards allowlisted requests and checks the body
// of every creation against the inference node's own shape. This one does not
// forward a caller's container description at all: a create
// request's body can ask for a privileged container, any mount, any image,
// and inspecting a body the daemon then interprets means keeping up with
// every field the Engine API has or will add. Instead the caller names the
// update-job image digest and three values, and the proxy writes the
// container description itself -- one image repository, one command, three
// mounts, fixed labels, no privileges. What the caller can influence is
// exactly what the fields below admit, each validated by shape.
//
// A container this proxy created is the only one the caller may start,
// inspect, or read the logs of; the proxy recognizes it by a label only it
// sets, read back from the daemon, so a restarted proxy still knows its
// own jobs.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// UpdateJobLabel marks a container this proxy created as an update-job.
// Only this proxy sets it (the create body is its own), so a container
// carrying it is one the caller may start and read.
const UpdateJobLabel = "ai.onprem.update-job"

// trustedCertificateAuthoritiesBundleVolume is the shared trust bundle's
// named volume, as the release's compose project names it: the system roots
// plus the operator's own certificate authorities, which the compose stack's
// trusted-certificate-authorities-bundle-writer publishes at every start.
// The update job, which no compose file creates, mounts it
// read-only where every control plane container reads it.
const trustedCertificateAuthoritiesBundleVolume = "onprem-ai-control-plane_trusted-certificate-authorities-bundle"

// trustedCertificateAuthoritiesBundleMount is where the bundle volume is
// mounted; SSL_CERT_FILE names the bundle in it.
const trustedCertificateAuthoritiesBundleMount = "/var/lib/onprem-ai/trusted-certificate-authorities-bundle"

// updateJobConfiguration is the one kind of container the control-plane
// proxy creates.
type updateJobConfiguration struct {
	// ImageRepository is the only repository an update-job image may come
	// from, without tag or digest: platform.registry.onprem.ai/platform/control-plane/update-job.
	ImageRepository string
	// InstallDirectory is the control plane's install directory on the
	// host; the job reads and writes the compose file and its own status
	// there, mounted at the same path.
	InstallDirectory string
	// DataDirectory is the control plane's data folder on the host (its
	// generated settings, secrets, certificate files and state), mounted at
	// the same path.
	DataDirectory string
	// ConfigDirectory is the platform's folder of the administrator's files
	// on the host (/etc/onprem-ai), mounted read-only at the same path: the
	// platform never writes it.
	ConfigDirectory string
	// DockerSocket is the host's container engine socket the job drives
	// compose through (Docker's, or Podman's Docker-compatible one); mounted
	// at /var/run/docker.sock in the job, where its docker CLI looks.
	DockerSocket string
	// SoftwareReleaseURL is where the job reads the release it installs:
	// the same distribution service the control plane reads its offer from.
	SoftwareReleaseURL string
	// ExtraHosts are host entries the machine gives the control plane's
	// services (its compose.override.yaml, e.g. a DNS name its resolver does
	// not know), given to the update-job too so it reaches what they reach.
	// Each is "name:address", validated at startup.
	ExtraHosts []string
	// LogMaxSize is the size of one file of the job's log, kept in up to 3
	// files: 50m on Docker, 150m on Podman, whose log driver keeps one file
	// whatever max-file says, so the job keeps 150 MB of log on either.
	LogMaxSize string
	// HTTPSProxy and NoProxy are the operator's forward proxy, the HTTPS_PROXY
	// and NO_PROXY settings of the control plane's config file, which compose
	// gives this service in its own environment, handed on to the update-job:
	// the job is no compose service, so its environment is the description
	// this proxy writes. NO_PROXY arrives with the loopback addresses and
	// every compose service already in it. An empty HTTPS_PROXY is no proxy.
	HTTPSProxy string
	NoProxy    string
}

// UpdateJobRequest is what the caller may say about an update-job: the
// digest of the update-job image to run (the target release's, from its
// manifest), the release to update to, and that release manifest's sha256.
type UpdateJobRequest struct {
	ImageDigest    string `json:"image_digest"`
	TargetRelease  string `json:"target_release"`
	ManifestSHA256 string `json:"manifest_sha256"`
	// UpdateRequestID is the control plane's record of the request; the job
	// writes it into its status so the result joins the request.
	UpdateRequestID string `json:"update_request_id"`
}

var (
	sha256DigestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	hexSHA256Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// A release in the vocabulary the release pipeline publishes: X.Y.Z or
	// X.Y.Z-suffix.N.
	releasePattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[a-z]+\.[0-9]+)?$`)
	uuidPattern    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	// A host entry: a DNS name and an IPv4 or IPv6 address.
	extraHostPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?:[0-9A-Fa-f.:]+$`)
	// A Docker container id, full or short, as the daemon returns it, or
	// the name this proxy gives an update-job.
	containerIDPattern = regexp.MustCompile(`^([0-9a-f]{12,64}|onprem-ai-update-job-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)
)

// ParseExtraHosts reads the comma-separated host entries the proxy was
// started with, refusing any that is not name:address.
func ParseExtraHosts(value string) ([]string, error) {
	hosts := []string{}
	for _, entry := range strings.Split(value, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if !extraHostPattern.MatchString(entry) {
			return nil, fmt.Errorf("the host entry %q is not name:address", entry)
		}
		hosts = append(hosts, entry)
	}
	return hosts, nil
}

// validate names the first field that does not have its shape, so the
// caller's error says which value was wrong.
func (r UpdateJobRequest) validate() error {
	switch {
	case !sha256DigestPattern.MatchString(r.ImageDigest):
		return fmt.Errorf("image_digest %q is not sha256:<64 lowercase hex characters>", r.ImageDigest)
	case !releasePattern.MatchString(r.TargetRelease):
		return fmt.Errorf("target_release %q is not a release like 3.3.0 or 3.3.0-rc.1", r.TargetRelease)
	case !hexSHA256Pattern.MatchString(r.ManifestSHA256):
		return fmt.Errorf("manifest_sha256 %q is not 64 lowercase hex characters", r.ManifestSHA256)
	case !uuidPattern.MatchString(r.UpdateRequestID):
		return fmt.Errorf("update_request_id %q is not a lowercase UUID", r.UpdateRequestID)
	}
	return nil
}

// containerCreateBody is the Engine API container description the proxy
// sends for an update-job. Everything in it is the proxy's own except the
// image digest and the three environment values, which validate() fixed
// to their shapes.
func (c updateJobConfiguration) containerCreateBody(request UpdateJobRequest) ([]byte, error) {
	body := map[string]any{
		"Image": c.ImageRepository + "@" + request.ImageDigest,
		"Env": []string{
			"UPDATE_TARGET_RELEASE=" + request.TargetRelease,
			"UPDATE_MANIFEST_SHA256=" + request.ManifestSHA256,
			"UPDATE_REQUEST_ID=" + request.UpdateRequestID,
			"CONTROL_PLANE_INSTALL_DIRECTORY=" + c.InstallDirectory,
			"CONTROL_PLANE_DATA_DIRECTORY=" + c.DataDirectory,
			// The shared trust bundle, mounted below: the job's program and
			// the docker command line it starts are Go, which read
			// SSL_CERT_FILE, so every connection the job makes trusts the
			// system roots plus the operator's own certificate authorities.
			"SSL_CERT_FILE=" + trustedCertificateAuthoritiesBundleMount + "/ca-bundle.pem",
			"SOFTWARE_RELEASE_URL=" + c.SoftwareReleaseURL,
			// The operator's forward proxy, the same HTTPS_PROXY and NO_PROXY
			// settings the compose services read from .env, handed on from
			// this service's own environment: the job's program reads the
			// saved settings from the mounted .env itself (onprem-ai-ctl
			// update-job); these two variables give every other program in
			// the job's container the same settings, and NO_PROXY keeps the
			// loopback and the compose services out of the proxy, so nothing
			// the job starts sends the machine's internal traffic there.
			// Empty values, which no proxy is saved produces, read as no
			// proxy to every reader.
			"HTTPS_PROXY=" + c.HTTPSProxy,
			"NO_PROXY=" + c.NoProxy,
		},
		"Labels": map[string]string{
			UpdateJobLabel: request.UpdateRequestID,
		},
		"HostConfig": map[string]any{
			"Binds": []string{
				c.DockerSocket + ":/var/run/docker.sock",
				c.InstallDirectory + ":" + c.InstallDirectory,
				c.DataDirectory + ":" + c.DataDirectory,
				c.ConfigDirectory + ":" + c.ConfigDirectory + ":ro",
				// The shared trust bundle, read-only as every control plane
				// service mounts it; the running compose stack's writer
				// published it before the update-sidecar that asked for this
				// job started.
				trustedCertificateAuthoritiesBundleVolume + ":" + trustedCertificateAuthoritiesBundleMount + ":ro",
			},
			// The job pulls images and talks to the distribution service.
			"NetworkMode": "bridge",
			"Privileged":  false,
			// Every capability but the three a root process needs to write the
			// install directory as the installer left it: DAC_OVERRIDE and
			// FOWNER to write and set the mode of files in root's 0700 secrets
			// directory, and CHOWN to give a secret a new release adds to the
			// one user id that reads it (a compose secret reaches its container
			// with the host file's owner).
			"CapDrop": []string{"ALL"},
			"CapAdd":  []string{"CHOWN", "DAC_OVERRIDE", "FOWNER"},
			// label=disable: the job mounts the engine's socket and the install
			// directory, and on an SELinux machine a container's label may use
			// neither (Podman's socket is var_run_t, the install directory
			// usr_t). It is the documented way to give a container an engine
			// socket; on a machine without SELinux it changes nothing.
			"SecurityOpt":   []string{"no-new-privileges", "label=disable"},
			"RestartPolicy": map[string]any{"Name": "no"},
			"ExtraHosts":    c.ExtraHosts,
			// Capped as every control plane service's log is (the compose
			// file's x-logging): the job is kept after it exits, and the
			// engine's default log keeps growing without end. On Podman
			// json-file is k8s-file, which keeps one file of LogMaxSize.
			"LogConfig": map[string]any{
				"Type":   "json-file",
				"Config": map[string]string{"max-size": c.LogMaxSize, "max-file": "3"},
			},
			// Kept after it exits: its log is the update's record until the
			// next update-job replaces it.
			"AutoRemove": false,
		},
	}
	return json.Marshal(body)
}

// updateJobHandler serves the control-plane proxy's API. Its paths are its
// own vocabulary, not Docker's, so nothing a Docker client knows how to ask
// reaches the daemon unexamined.
type updateJobHandler struct {
	configuration updateJobConfiguration
	docker        *http.Client
	dockerBaseURL string
	logger        *slog.Logger
}

const maxUpdateJobRequestBytes = 4096

func (h *updateJobHandler) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	switch {
	case request.Method == http.MethodGet && request.URL.Path == "/_ping":
		h.forward(response, request, http.MethodGet, "/_ping", nil)
	case request.Method == http.MethodGet && request.URL.Path == "/system/df":
		h.diskUsage(response, request)
	case request.Method == http.MethodPost && request.URL.Path == "/update-jobs/create":
		h.create(response, request)
	case request.Method == http.MethodPost && strings.HasPrefix(request.URL.Path, "/update-jobs/") &&
		strings.HasSuffix(request.URL.Path, "/start"):
		h.onOwnJob(response, request, strings.TrimSuffix(strings.TrimPrefix(request.URL.Path, "/update-jobs/"), "/start"),
			http.MethodPost, "/start")
	case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/update-jobs/") &&
		strings.HasSuffix(request.URL.Path, "/logs"):
		h.onOwnJob(response, request, strings.TrimSuffix(strings.TrimPrefix(request.URL.Path, "/update-jobs/"), "/logs"),
			http.MethodGet, "/logs?stdout=1&stderr=1&tail=500")
	case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/update-jobs/by-request/"):
		h.findByRequest(response, request, strings.TrimPrefix(request.URL.Path, "/update-jobs/by-request/"))
	case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/update-jobs/"):
		h.onOwnJob(response, request, strings.TrimPrefix(request.URL.Path, "/update-jobs/"),
			http.MethodGet, "/json")
	default:
		h.refuse(response, request, http.StatusForbidden,
			"this proxy creates, starts and reads update-jobs, and reads the engine's disk usage, only; this request is not one of those")
	}
}

// create pulls the named update-job image by digest and creates its
// container from the proxy's own description. The answer is the daemon's
// (the new container's id), or its refusal with the daemon's own detail.
func (h *updateJobHandler) create(response http.ResponseWriter, request *http.Request) {
	payload, err := io.ReadAll(io.LimitReader(request.Body, maxUpdateJobRequestBytes+1))
	if err != nil {
		h.refuse(response, request, http.StatusBadRequest, "could not read the request body: "+err.Error())
		return
	}
	if len(payload) > maxUpdateJobRequestBytes {
		h.refuse(response, request, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("the request body is over %d bytes; an update-job request is four short values", maxUpdateJobRequestBytes))
		return
	}
	// The update-sidecar writes the request, and it is a container of its
	// own: an update, or one that goes back, replaces it and this proxy at
	// different moments, so the sidecar of another release can ask. A field
	// this proxy does not know is ignored (docs/architecture/updates.md, "What
	// more than one release reads is read tolerantly"), and it reaches
	// nothing: the container description is the proxy's own, from the four
	// fields validate() checks.
	var jobRequest UpdateJobRequest
	if err := json.NewDecoder(bytes.NewReader(payload)).Decode(&jobRequest); err != nil {
		h.refuse(response, request, http.StatusBadRequest,
			"the request is not {image_digest, target_release, manifest_sha256, update_request_id}: "+err.Error())
		return
	}
	if err := jobRequest.validate(); err != nil {
		h.refuse(response, request, http.StatusBadRequest, err.Error())
		return
	}
	image := h.configuration.ImageRepository + "@" + jobRequest.ImageDigest
	// The pull: a digest reference, so what runs is what the manifest names.
	pullQuery := "/images/create?" + url.Values{
		"fromImage": {h.configuration.ImageRepository},
		"tag":       {jobRequest.ImageDigest},
	}.Encode()
	pullAnswer, err := h.dockerRequest(request, http.MethodPost, pullQuery, nil)
	if err != nil {
		h.refuse(response, request, http.StatusBadGateway, "the Docker socket did not answer the image pull: "+err.Error())
		return
	}
	pullBody, _ := io.ReadAll(pullAnswer.Body)
	_ = pullAnswer.Body.Close()
	if pullAnswer.StatusCode != http.StatusOK {
		h.relayDockerRefusal(response, request, "pulling "+image, pullAnswer.StatusCode, pullBody)
		return
	}
	// The pull answers 200 and streams progress; a failure mid-stream is an
	// error line in the stream, not a status.
	if streamError := pullStreamError(pullBody); streamError != "" {
		h.relayDockerRefusal(response, request, "pulling "+image, http.StatusBadGateway, []byte(streamError))
		return
	}
	body, err := h.configuration.containerCreateBody(jobRequest)
	if err != nil {
		h.refuse(response, request, http.StatusInternalServerError, "could not write the container description: "+err.Error())
		return
	}
	createAnswer, err := h.dockerRequest(request, http.MethodPost,
		"/containers/create?name=onprem-ai-update-job-"+jobRequest.UpdateRequestID, body)
	if err != nil {
		h.refuse(response, request, http.StatusBadGateway, "the Docker socket did not answer the container creation: "+err.Error())
		return
	}
	defer func() { _ = createAnswer.Body.Close() }()
	createBody, _ := io.ReadAll(createAnswer.Body)
	if createAnswer.StatusCode != http.StatusCreated {
		h.relayDockerRefusal(response, request, "creating the update-job container from "+image, createAnswer.StatusCode, createBody)
		return
	}
	h.logger.Info("created an update-job", "image", image, "target_release", jobRequest.TargetRelease,
		"update_request_id", jobRequest.UpdateRequestID)
	response.Header().Set("Content-Type", "application/json")
	response.WriteHeader(http.StatusCreated)
	_, _ = response.Write(createBody)
}

// onOwnJob performs one operation on a container, only if the daemon says
// it carries the update-job label this proxy alone sets.
func (h *updateJobHandler) onOwnJob(response http.ResponseWriter, request *http.Request, containerID, method, operation string) {
	if !containerIDPattern.MatchString(containerID) {
		h.refuse(response, request, http.StatusBadRequest,
			fmt.Sprintf("%q is not a container id", containerID))
		return
	}
	inspection, err := h.dockerRequest(request, http.MethodGet, "/containers/"+containerID+"/json", nil)
	if err != nil {
		h.refuse(response, request, http.StatusBadGateway, "the Docker socket did not answer: "+err.Error())
		return
	}
	inspectionBody, _ := io.ReadAll(inspection.Body)
	_ = inspection.Body.Close()
	if inspection.StatusCode != http.StatusOK {
		h.relayDockerRefusal(response, request, "reading the container "+containerID, inspection.StatusCode, inspectionBody)
		return
	}
	var described struct {
		Config struct {
			Labels map[string]string `json:"Labels"`
			Image  string            `json:"Image"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(inspectionBody, &described); err != nil {
		h.refuse(response, request, http.StatusBadGateway, "the daemon's container description is not readable: "+err.Error())
		return
	}
	if _, ours := described.Config.Labels[UpdateJobLabel]; !ours ||
		!strings.HasPrefix(described.Config.Image, h.configuration.ImageRepository+"@") {
		h.refuse(response, request, http.StatusForbidden,
			fmt.Sprintf("the container %s is not an update-job this proxy created", containerID))
		return
	}
	if operation == "/json" {
		response.Header().Set("Content-Type", "application/json")
		_, _ = response.Write(inspectionBody)
		return
	}
	h.forward(response, request, method, "/containers/"+containerID+operation, nil)
}

// findByRequest answers the update-job created for one update request,
// found by the name the proxy gave it; the answer is the daemon's
// description, or its 404 when there is none.
func (h *updateJobHandler) findByRequest(response http.ResponseWriter, request *http.Request, updateRequestID string) {
	if !uuidPattern.MatchString(updateRequestID) {
		h.refuse(response, request, http.StatusBadRequest,
			fmt.Sprintf("update request id %q is not a lowercase UUID", updateRequestID))
		return
	}
	h.onOwnJob(response, request, "onprem-ai-update-job-"+updateRequestID, http.MethodGet, "/json")
}

func (h *updateJobHandler) forward(response http.ResponseWriter, request *http.Request, method, path string, body []byte) {
	answer, err := h.dockerRequest(request, method, path, body)
	if err != nil {
		h.refuse(response, request, http.StatusBadGateway, "the Docker socket did not answer: "+err.Error())
		return
	}
	defer func() { _ = answer.Body.Close() }()
	if contentType := answer.Header.Get("Content-Type"); contentType != "" {
		response.Header().Set("Content-Type", contentType)
	}
	response.WriteHeader(answer.StatusCode)
	_, _ = io.Copy(response, answer.Body)
}

func (h *updateJobHandler) dockerRequest(request *http.Request, method, path string, body []byte) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	outgoing, err := http.NewRequestWithContext(request.Context(), method, h.dockerBaseURL+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		outgoing.Header.Set("Content-Type", "application/json")
	}
	return h.docker.Do(outgoing)
}

// relayDockerRefusal passes the daemon's own reason on, with what the proxy
// was doing, so the caller's error names both.
func (h *updateJobHandler) relayDockerRefusal(response http.ResponseWriter, request *http.Request, doing string, status int, body []byte) {
	detail := strings.TrimSpace(string(body))
	var message struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &message) == nil && message.Message != "" {
		detail = message.Message
	}
	if status < 400 {
		status = http.StatusBadGateway
	}
	h.refuse(response, request, status, fmt.Sprintf("Docker refused %s (HTTP %d): %s", doing, status, detail))
}

func (h *updateJobHandler) refuse(response http.ResponseWriter, request *http.Request, status int, reason string) {
	h.logger.Warn("refused an update-job request", "method", request.Method, "path", request.URL.Path,
		"status", status, "reason", reason)
	response.Header().Set("Content-Type", "application/json")
	response.WriteHeader(status)
	_ = json.NewEncoder(response).Encode(map[string]string{"message": reason})
}

// pullStreamError is the first error line of an image pull's progress
// stream, or empty when the pull finished.
func pullStreamError(stream []byte) string {
	decoder := json.NewDecoder(bytes.NewReader(stream))
	for {
		var line struct {
			Error string `json:"error"`
		}
		if err := decoder.Decode(&line); err != nil {
			return ""
		}
		if line.Error != "" {
			return line.Error
		}
	}
}

// engineDiskUsage is the part of the engine's GET /system/df answer the
// control plane's disk usage read adds up: sizes, states and the control
// plane's own volume names. Everything else the engine answers (container
// commands, labels, mounts, image tags) stays here: every service on the
// compose network reaches this proxy.
type engineDiskUsage struct {
	LayersSize int64 `json:"LayersSize"`
	Images     []struct {
		ID         string `json:"Id"`
		Size       int64  `json:"Size"`
		SharedSize int64  `json:"SharedSize"`
		Containers int64  `json:"Containers"`
	} `json:"Images"`
	Containers []struct {
		SizeRw int64  `json:"SizeRw"`
		State  string `json:"State"`
	} `json:"Containers"`
	Volumes []struct {
		Name      string `json:"Name"`
		UsageData struct {
			Size     int64 `json:"Size"`
			RefCount int64 `json:"RefCount"`
		} `json:"UsageData"`
	} `json:"Volumes"`
	BuildCache []struct {
		Size   int64 `json:"Size"`
		InUse  bool  `json:"InUse"`
		Shared bool  `json:"Shared"`
	} `json:"BuildCache"`
}

// diskUsage answers what the engine's stores hold on disk, for the control
// plane's disk usage read, in the fields it adds up only.
func (h *updateJobHandler) diskUsage(response http.ResponseWriter, request *http.Request) {
	answer, err := h.dockerRequest(request, http.MethodGet, "/system/df", nil)
	if err != nil {
		h.refuse(response, request, http.StatusBadGateway, "the Docker socket did not answer: "+err.Error())
		return
	}
	defer func() { _ = answer.Body.Close() }()
	body, err := io.ReadAll(answer.Body)
	if err != nil {
		h.refuse(response, request, http.StatusBadGateway, "could not read the engine's disk usage: "+err.Error())
		return
	}
	if answer.StatusCode != http.StatusOK {
		h.relayDockerRefusal(response, request, "reading the engine's disk usage", answer.StatusCode, body)
		return
	}
	var usage engineDiskUsage
	if err := json.Unmarshal(body, &usage); err != nil {
		h.refuse(response, request, http.StatusBadGateway, "the engine's disk usage is not the JSON it documents: "+err.Error())
		return
	}
	response.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(response).Encode(usage)
}
