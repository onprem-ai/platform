package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"

	"github.com/google/uuid"

	"github.com/onprem-ai/platform/planes/control/ctl/internal/controlplane"
	"github.com/onprem-ai/platform/planes/control/ctl/internal/engine"
)

const updateUsage = `Usage: onprem-ai-ctl update [--dry-run] [--json] [--software-release-url URL]

  Update the control plane installed on this machine, as root, by one step: to
  the release the release server names as its next update. A control plane
  never skips a minor release, so reaching the newest release can take several
  updates; run it again after each one. No release can be chosen here. It
  downloads the release and checks it against its release manifest, downloads its images while the control plane
  keeps serving, updates the database, switches, and waits until the new
  release is healthy. When it is not, it goes back to the previous release,
  which serves again (the database keeps the update's additions, which it
  ignores). It then replaces this program with the release's.

  The control plane's own Updates page does the same, from the control plane:
  use this on the machine when that page cannot be reached. The update's status
  is shown there too, and its log is kept in
  /var/lib/onprem-ai/control-plane/state/updates/ (on macOS in
  /Users/Shared/onprem-ai/var/control-plane/state/updates/).

Options:
  --dry-run
      Say which release the update would take, and change nothing, as root: it
      sends the release server this machine's id, installed release, operating
      system and architecture, prints the next step it names with its reason,
      and exits 0 whether or not there is one. It downloads and writes nothing.
      When the release server cannot be asked, it says why and exits 1.

  --json
      With --dry-run, print one JSON object instead of the sentence:
      {"installed_release": "5.7.1", "next_release": "5.8.3" or null (up to
       date, or the reason says why not now), "newest_release": "5.9.1" or null
       (the release server named none), "reason": "..." or null}.
      Refused without --dry-run.

  --software-release-url URL
      Where this program asks for the next update and downloads the platform's
      own programs and release manifests. Default: the URL the install used (https://get.onprem.ai
      unless a mirror was named). License checks, model weights and Docker
      images do not use it.
`

// Update job variables, set by the container-admission-control when it starts the update
// job the control plane asked for, never by hand.
const (
	updateJobTargetRelease      = "UPDATE_TARGET_RELEASE"
	updateJobManifestSHA256     = "UPDATE_MANIFEST_SHA256"
	updateJobRequestID          = "UPDATE_REQUEST_ID"
	updateJobInstallDir         = "CONTROL_PLANE_INSTALL_DIRECTORY"
	updateJobDataDirectory      = "CONTROL_PLANE_DATA_DIRECTORY"
	updateJobSoftwareReleaseURL = "SOFTWARE_RELEASE_URL"
	// The container-admission-control of the release that is updated starts
	// this release's job: releases before 5.11 name the URL so.
	updateJobEarlierSoftwareReleaseURL = "DISTRIBUTION_BASE_URL"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func runUpdateCommand(ctx context.Context, args []string, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onprem-ai-ctl update", flag.ContinueOnError)
	softwareReleaseURL := flags.String("software-release-url", "", "")
	dryRun := flags.Bool("dry-run", false, "")
	asJSON := flags.Bool("json", false, "")
	if refuseRemovedFlags("update", args, updateRemovedFlags, stderr) {
		_, _ = fmt.Fprint(stderr, "\n"+updateUsage)
		return 2
	}
	if code, proceed := parseFlags(flags, args, updateUsage, stdout, stderr); !proceed {
		return code
	}
	if !requireMachine(environment, "update", stderr) {
		return 1
	}
	layout := environment.machine.layout
	saved, err := environment.machine.machine.ReadEnvironment(layout.EnvironmentFile())
	if err != nil {
		return machineResult(err, "onprem-ai-ctl update", environment, stderr)
	}
	if *softwareReleaseURL == "" {
		*softwareReleaseURL = controlplane.CurrentSoftwareReleaseURL(saved["SOFTWARE_RELEASE_URL"])
		if *softwareReleaseURL == "" {
			*softwareReleaseURL = environment.machine.distribution
		}
	}
	// The proxy the install saved in .env carries this update's own
	// downloads, explicitly through the HTTP transport, never by accident of
	// the shell's HTTPS_PROXY: sudo drops that variable, so an update that
	// read the shell would go direct where the install went through the
	// proxy (issue #348).
	outboundProxy, err := controlplane.ResolveOutboundProxy(saved, layout.EnvironmentFile())
	if err != nil {
		return machineResult(err, "onprem-ai-ctl update", environment, stderr)
	}
	if *asJSON && !*dryRun {
		_, _ = fmt.Fprint(stderr, "Error: --json goes with --dry-run: the update itself prints its steps. Nothing was changed.\n\n"+updateUsage)
		return 2
	}
	installer := newInstaller(environment, *softwareReleaseURL, outboundProxy, stdout)
	next, err := nextControlPlaneRelease(ctx, environment, installer)
	if err != nil {
		return machineResult(err, "onprem-ai-ctl update", environment, stderr)
	}
	release, reason := next.release, next.reason
	if *dryRun {
		return printNextUpdate(next, *asJSON, stdout)
	}
	if release == "" {
		message := "The control plane is up to date: the release server names no next update."
		if reason != nil {
			message = "The release server names no next update: " + reason.Message
		}
		_, _ = fmt.Fprintln(stdout, "==> "+message)
		return 0
	}
	if reason != nil {
		_, _ = fmt.Fprintln(stdout, "==> "+reason.Message)
	}
	// The update is carried out by the target release's own program: this
	// process is replaced by it, and answers only when it is that program.
	if err := handOverUpdate(ctx, installer, release, "", *softwareReleaseURL); err != nil {
		return machineResult(err, "onprem-ai-ctl update", environment, stderr)
	}
	requestID, err := uuid.NewV7()
	if err != nil {
		return machineResult(err, "onprem-ai-ctl update", environment, stderr)
	}
	return runUpdate(ctx, installer, controlplane.UpdateRequest{
		Release: release, UpdateRequestID: requestID.String(),
	}, environment, true, "", stdout, stderr)
}

// nextUpdate is the release server's answer for this control plane.
type nextUpdate struct {
	installed string
	release   string
	newest    string
	reason    *controlplane.NextUpdateReason
}

// nextControlPlaneRelease asks the release server which release this control plane
// takes next: an empty release with the reason when it names none.
func nextControlPlaneRelease(ctx context.Context, environment controlPlaneEnvironmentValues, installer controlplane.Installer) (nextUpdate, error) {
	layout := environment.machine.layout
	installed, err := controlplane.InstalledRelease(environment.machine.machine, layout)
	if err != nil {
		return nextUpdate{}, err
	}
	if installed.Release == "" {
		return nextUpdate{}, controlplane.Expected("control-plane-not-installed",
			"No control plane is installed on this machine, so there is nothing to update. Install one with onprem-ai-ctl install.")
	}
	identity, err := environment.machine.machine.ReadEnvironment(layout.MachineIdentityFile())
	if err != nil {
		return nextUpdate{}, err
	}
	answer, err := installer.Distribution.NextUpdate(ctx, controlplane.NextUpdateRequest{
		Channel:       controlplane.ChannelOfRelease(installed.Release),
		ControlPlanes: []controlplane.NextUpdateMachine{controlplane.ThisControlPlane(identity["CONTROL_PLANE_NODE_ID"], installed.Release)},
	})
	if err != nil {
		return nextUpdate{}, err
	}
	release, reason := answer.ControlPlaneStep()
	return nextUpdate{installed: installed.Release, release: release, newest: answer.NewestRelease, reason: reason}, nil
}

// printNextUpdate is update --dry-run's answer: one sentence, or one JSON object.
func printNextUpdate(next nextUpdate, asJSON bool, stdout io.Writer) int {
	if asJSON {
		answer := map[string]any{"installed_release": next.installed, "next_release": nil, "newest_release": nil, "reason": nil}
		if next.release != "" {
			answer["next_release"] = next.release
		}
		if next.newest != "" {
			answer["newest_release"] = next.newest
		}
		if next.reason != nil {
			answer["reason"] = next.reason.Message
		}
		encoded, err := json.Marshal(answer)
		if err != nil {
			return 1
		}
		_, _ = fmt.Fprintln(stdout, string(encoded))
		return 0
	}
	switch {
	case next.release == "" && next.reason != nil:
		_, _ = fmt.Fprintf(stdout, "The control plane runs %s; the release server names no next update: %s\n", next.installed, next.reason.Message)
	case next.release == "":
		_, _ = fmt.Fprintf(stdout, "The control plane runs %s and is up to date: the release server names no next update.\n", next.installed)
	case next.reason != nil:
		_, _ = fmt.Fprintf(stdout, "The control plane runs %s; the next update is %s: %s Nothing was changed.\n", next.installed, next.release, next.reason.Message)
	default:
		_, _ = fmt.Fprintf(stdout, "The control plane runs %s; the next update is %s. Nothing was changed.\n", next.installed, next.release)
	}
	return 0
}

// runUpdateJob is the update job's entry: the request comes from the variables
// the container-admission-control set, and the install directory is mounted at its path.
// The update job runs as root inside its container and writes only there.
// insideUpdateJobContainer says whether this process runs inside a container, as
// the update job does; the tests replace it.
var insideUpdateJobContainer = func() bool {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	return false
}

// updateJobReleaseURL is the software release server the job was given; empty
// when it was given none.
func updateJobReleaseURL(getenv func(string) string) string {
	named := getenv(updateJobSoftwareReleaseURL)
	if named == "" {
		named = getenv(updateJobEarlierSoftwareReleaseURL)
	}
	return controlplane.CurrentSoftwareReleaseURL(named)
}

func runUpdateJob(ctx context.Context, environment controlPlaneEnvironmentValues, stdout, stderr io.Writer) int {
	// update-job is the program of the update job container, which the
	// container-admission-control starts for the update the control plane requested.
	// It is no command: run on the machine, it would update to any release it is
	// handed, around the release server (docs/architecture/updates.md, "The principle").
	if !insideUpdateJobContainer() {
		_, _ = fmt.Fprintln(stderr, "onprem-ai-ctl update-job is the program of the update job container and runs only there; nothing was changed. "+
			"Update the control plane from the Updates page, or with sudo onprem-ai-ctl update on this machine.")
		return 2
	}
	getenv := environment.getenv
	request := controlplane.UpdateRequest{
		Release: getenv(updateJobTargetRelease), ManifestSHA256: getenv(updateJobManifestSHA256), UpdateRequestID: getenv(updateJobRequestID),
	}
	directory := getenv(updateJobInstallDir)
	if request.Release == "" || request.ManifestSHA256 == "" || directory == "" || !uuidPattern.MatchString(request.UpdateRequestID) {
		_, _ = fmt.Fprintf(stderr, "Error: the update job needs %s, %s, %s (a lowercase UUID) and %s; the control plane's update-sidecar sets them.\n",
			updateJobTargetRelease, updateJobManifestSHA256, updateJobRequestID, updateJobInstallDir)
		return 2
	}
	// The data folder the job was given. A control plane older than 5.7.1
	// starts its update job without it: the job then writes its refusal
	// where that release's update-sidecar reads it (the install directory's
	// state), and changes nothing.
	refusal := ""
	data := getenv(updateJobDataDirectory)
	if data == "" {
		data = directory
		refusal = "The control plane was not updated: its update job cannot reach the control plane's data folder, so moving the data would lose it. Nothing was changed. Update the control plane from the Updates page, which takes the step the release server names."
	}
	// The data is where it is now: in the install directory until this
	// update moves it into the data folder it was given.
	environment.machine.layout = environment.machine.machine.WhereTheDataIs(controlplane.Layout{Directory: directory, Data: data})
	// The update job runs in its own container: the engine this machine
	// records, driven through the engine's socket mounted at Docker's path.
	environment.machine.engine = containerEngineOf(environment.machine.layout, false)
	// The container-admission-control mounts the shared trust bundle the
	// compose stack's writer published and points SSL_CERT_FILE at it, which
	// this process and the docker command line it starts read (issue #350).
	// A bundle that is not there stops the job before any connection, with
	// the reason, instead of every download failing on its certificate.
	if refusal := updateJobTrustBundleRefusal(getenv("SSL_CERT_FILE")); refusal != nil {
		_, _ = fmt.Fprintln(stderr, refusal.Render())
		return 1
	}
	inJob := true
	softwareReleaseURL := updateJobReleaseURL(getenv)
	if softwareReleaseURL == "" {
		softwareReleaseURL = environment.machine.distribution
	}
	// The proxy the install saved in the install directory's .env carries
	// this job's own downloads, the way the install's and the update's did:
	// read from the mounted file, never from the container's environment by
	// accident (issue #348).
	saved, err := environment.machine.machine.ReadEnvironment(environment.machine.layout.EnvironmentFile())
	if err != nil {
		return machineResult(err, "onprem-ai-ctl update", environment, stderr)
	}
	outboundProxy, err := controlplane.ResolveOutboundProxy(saved, environment.machine.layout.EnvironmentFile())
	if err != nil {
		return machineResult(err, "onprem-ai-ctl update", environment, stderr)
	}
	installer := newInstaller(environment, softwareReleaseURL, outboundProxy, stdout)
	installer.Stack = environment.machine.stackOn(inJob)
	installer.StackForLayout = func(layout controlplane.Layout) engine.Stack {
		return environment.machine.stackFor(layout, inJob)
	}
	installer.InJob = inJob
	// The job's container has no systemd: the unit is the host's to write
	// (install, start).
	installer.Keeper = nil
	// The job has no firewall-cmd: the ports were opened by the install, and
	// onprem-ai-ctl update on the host opens them again when it runs.
	installer.Firewall = nil
	return runUpdate(ctx, installer, request, environment, false, refusal, stdout, stderr)
}

// runUpdate carries out one update. The update's status file carries its
// outcome to the control plane, which writes the error report of an unexpected
// one; reportHere is whether this run writes that report itself, for the person
// who ran it on the machine (the update job's control plane writes its own).
func runUpdate(ctx context.Context, installer controlplane.Installer, request controlplane.UpdateRequest,
	environment controlPlaneEnvironmentValues, reportHere bool, refusal string, stdout, stderr io.Writer,
) int {
	updater := &controlplane.Updater{Installer: installer, Log: stdout, Refusal: refusal}
	err := updater.Update(ctx, request)
	if err == nil && installer.Keeper != nil {
		// On the host, a healthy update also installs and starts the unit
		// that keeps the control plane running, with the new release's
		// program (the update job's container has no systemd).
		if err := installer.Keeper.Install(ctx, installer.Layout, installer.Engine); err != nil {
			return machineResult(controlplane.Expected("keeper-not-installed", fmt.Sprintf(
				"The control plane runs the new release, but the unit that keeps it running (%s) could not be installed (%v). Run sudo onprem-ai-ctl start.",
				controlplane.KeeperUnitName, err)), "onprem-ai-ctl update", environment, stderr)
		}
		if err := installer.Keeper.Start(ctx); err != nil {
			return machineResult(controlplane.Expected("keeper-not-started", fmt.Sprintf(
				"The control plane runs the new release, but the unit that keeps it running (%s) did not start (%v). Read why with journalctl -u %s, then run sudo onprem-ai-ctl start.",
				controlplane.KeeperUnitName, err, controlplane.KeeperUnitName)), "onprem-ai-ctl update", environment, stderr)
		}
	}
	var failure *controlplane.UpdateFailure
	if errors.As(err, &failure) {
		if failure.Cause == controlplane.CauseExpected || !reportHere {
			_, _ = fmt.Fprintf(stderr, "\nError: %s\n", failure.Message)
			return 1
		}
		err = controlplane.Unexpected("update-"+failure.Phase, failure.Message)
	}
	return machineResult(err, "onprem-ai-ctl update", environment, stderr)
}

// updateJobTrustBundleRefusal answers why the update job cannot trust the
// shared bundle SSL_CERT_FILE names, or nil when the bundle is a readable,
// non-empty file. The writer publishes it at every start of the control
// plane, so a missing bundle means the stack has not started on this
// machine since the bundle was introduced.
func updateJobTrustBundleRefusal(bundleFile string) *controlplane.OperatorMessage {
	fix := []string{
		"Start the control plane, which writes the bundle: sudo onprem-ai-ctl restart",
		"Start the update again from Configuration -> Updates",
	}
	if bundleFile == "" {
		return &controlplane.OperatorMessage{
			What:  "The update cannot check the certificates of the servers it downloads from.",
			Cause: []string{"SSL_CERT_FILE is not set in the update job's container."},
			Fix:   fix,
		}
	}
	content, err := os.ReadFile(bundleFile)
	if err == nil && len(bytes.TrimSpace(content)) > 0 {
		return nil
	}
	cause := bundleFile + " is empty."
	if err != nil {
		cause = bundleFile + " cannot be read: " + err.Error()
	}
	return &controlplane.OperatorMessage{
		What:  "The update cannot check the certificates of the servers it downloads from.",
		Cause: []string{cause},
		Fix:   fix,
	}
}
