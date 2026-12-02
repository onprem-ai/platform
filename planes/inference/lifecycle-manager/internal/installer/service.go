package installer

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/config"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/redaction"
)

// configurationLine is one setting the installer writes into the
// configuration file. An operator line is a value the operator passed to
// this install (a flag): it replaces the file's value, where a required
// setting the file already has stays the operator's.
type configurationLine struct {
	key      string
	value    string
	operator bool
}

// ForwardProxy is the forward proxy the operator passed to the install
// (--outbound-proxy-url, --outbound-proxy-exceptions); an empty field was not passed and leaves the
// file's value as it is.
type ForwardProxy struct {
	HTTPSProxy string
	NoProxy    string
}

// admissionControlSetting is the configuration setting naming the docker
// admission control's socket, the inference node's only way to Docker.
const admissionControlSetting = "CONTAINER_ADMISSION_CONTROL_SOCKET_PATH"

// requiredConfiguration is every setting an installed inference node needs,
// derived from the layout: the one list both a new configuration file and
// an existing one are written from, so a setting a later release needs is
// never missing from a file an earlier release wrote. distributionBaseURL is
// the download source this install used; the default service needs no line.
//
// The forward proxy the operator passed is written as operator lines: the
// operator is stating how this machine reaches the network, and a stale
// proxy in the file is exactly what they correct.
func (i *Installer) requiredConfiguration(distributionBaseURL string, proxy ForwardProxy) []configurationLine {
	lines := []configurationLine{
		{key: "INFERENCE_NODE_DATA_DIRECTORY", value: i.layout.DataDirectory},
		{key: "INFERENCE_NODE_CACHE_DIRECTORY", value: i.layout.CacheDirectory},
	}
	if i.layout.OS == "linux" {
		// The container-admission-control's socket: the node's only Docker access. The
		// macOS package installs no proxy, so its file carries no socket path.
		lines = append(lines,
			configurationLine{key: admissionControlSetting, value: i.layout.AdmissionControlSocket()},
			configurationLine{key: "MACHINE_IDENTITY_FILE", value: i.layout.MachineIdentityFile()},
		)
	}
	lines = append(lines, configurationLine{key: "VMAGENT_EXECUTABLE", value: filepath.Join(i.layout.InstallRoot, "vmagent")})
	if i.layout.OS == "linux" {
		// The engine is chosen once: a file that names one keeps it (a key
		// the file has is never replaced), and a first install writes the one
		// this machine offers.
		engine, err := i.ContainerEngine()
		if err != nil {
			engine = config.EngineDocker
		}
		lines = append(lines, configurationLine{key: "CONTAINER_ENGINE", value: string(engine)})
	}
	if resolved, _ := config.ResolveDistributionBaseURL(func(string) string { return distributionBaseURL }); resolved != config.DefaultDistributionBaseURL {
		// A mirror the node was installed from is where its later updates
		// come from too; without the line they would go to the public
		// service, which a site that needs a mirror cannot reach.
		lines = append(lines, configurationLine{key: "DISTRIBUTION_BASE_URL", value: distributionBaseURL})
	}
	if proxy.HTTPSProxy != "" {
		lines = append(lines, configurationLine{key: "HTTPS_PROXY", value: proxy.HTTPSProxy, operator: true})
	}
	if proxy.NoProxy != "" {
		lines = append(lines, configurationLine{key: "NO_PROXY", value: proxy.NoProxy, operator: true})
	}
	return lines
}

// WriteConfiguration writes the configuration file. A new file gets the
// control plane addresses and every required setting. An existing file
// belongs to the operator: every value in it is kept, and only a required
// setting it lacks is added, so a node installed by an earlier release gets
// the settings this release needs. The one value an install replaces is the
// control plane addresses, and only when the operator passed them
// (--control-plane-gateway-address): the operator is stating where the node
// connects, and a stale address in the file is exactly what they correct.
// The addresses are written comma-separated, in the given order, as
// BOOTSTRAP_CONTROL_PLANE_ADDRESSES. The forward proxy the operator passed
// (--outbound-proxy-url, --outbound-proxy-exceptions) replaces the file's the
// same way. The return says whether those addresses are now the file's.
func (i *Installer) WriteConfiguration(controlPlaneAddresses []string, distributionBaseURL string, proxy ForwardProxy) (applied bool, err error) {
	if err := i.adoptLegacyConfiguration(); err != nil {
		return false, err
	}
	path := i.path(i.layout.EnvFile)
	required := i.requiredConfiguration(distributionBaseURL, proxy)
	content, readErr := os.ReadFile(path) //nolint:gosec // the node's own configuration file, named by the layout
	if readErr == nil {
		i.say("Keeping the existing configuration at %s", i.layout.EnvFile)
		if err := i.addMissingConfiguration(path, string(content), required); err != nil {
			return false, err
		}
		if len(controlPlaneAddresses) == 0 {
			return false, nil
		}
		if err := i.SetControlPlaneAddresses(controlPlaneAddresses); err != nil {
			return false, err
		}
		return true, nil
	}
	if !errors.Is(readErr, fs.ErrNotExist) {
		return false, fmt.Errorf("could not read the configuration file %s: %w", i.layout.EnvFile, readErr)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // /etc/onprem-ai and its macOS equivalent are traversed by the service account; the file inside is 0600
		return false, fmt.Errorf("could not create the configuration directory %s: %w", filepath.Dir(i.layout.EnvFile), err)
	}
	var b strings.Builder
	b.WriteString("# The inference node service reads this file at startup.\n")
	b.WriteString("# Change a value, then restart the service:\n")
	fmt.Fprintf(&b, "#   %s\n\n", i.layout.RestartCommand)
	if len(controlPlaneAddresses) > 0 {
		fmt.Fprintf(&b, "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=%s\n", strings.Join(controlPlaneAddresses, ","))
	} else {
		b.WriteString("# The control plane machines this inference node connects to, comma-separated:\n")
		b.WriteString("BOOTSTRAP_CONTROL_PLANE_ADDRESSES=192.168.0.250\n")
	}
	for _, line := range required {
		fmt.Fprintf(&b, "%s=%s\n", line.key, line.value)
	}
	if err := writeConfigurationFile(path, b.String()); err != nil {
		return false, fmt.Errorf("could not write the configuration file %s: %w", i.layout.EnvFile, err)
	}
	return len(controlPlaneAddresses) > 0, nil
}

// addMissingConfiguration appends every required setting the existing file
// does not set, and says which. A key the file already has, with whatever
// value, is the operator's and stays; an operator line (a value passed to
// this install) replaces the file's value instead, and the run says so
// with the value redacted.
func (i *Installer) addMissingConfiguration(path, content string, required []configurationLine) error {
	lines := strings.Split(strings.TrimRight(content, "\n"), "\n")
	present := map[string]int{}
	for index, existing := range lines {
		trimmed := strings.TrimSpace(existing)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if key, _, found := strings.Cut(trimmed, "="); found {
			present[strings.TrimSpace(key)] = index
		}
	}
	var added, replaced []string
	// A DISTRIBUTION_BASE_URL naming the retired default download address
	// goes: the node reads a missing line as the current default, and an
	// address the operator meant as a mirror is any other one, kept.
	if index, found := present["DISTRIBUTION_BASE_URL"]; found {
		_, value, _ := strings.Cut(strings.TrimSpace(lines[index]), "=")
		if strings.TrimRight(strings.TrimSpace(value), "/") == config.RetiredDistributionBaseURL {
			lines = append(lines[:index], lines[index+1:]...)
			present = map[string]int{}
			for position, existing := range lines {
				trimmed := strings.TrimSpace(existing)
				if key, _, found := strings.Cut(trimmed, "="); found && trimmed != "" && !strings.HasPrefix(trimmed, "#") {
					present[strings.TrimSpace(key)] = position
				}
			}
			replaced = append(replaced, "DISTRIBUTION_BASE_URL")
		}
	}
	for _, line := range required {
		index, found := present[line.key]
		switch {
		case !found:
			lines = append(lines, fmt.Sprintf("%s=%s", line.key, line.value))
			added = append(added, line.key)
		case line.operator && lines[index] != line.key+"="+line.value:
			lines[index] = line.key + "=" + line.value
			replaced = append(replaced, line.key)
		}
	}
	// A proxy the operator passed replaces the file's value in every
	// spelling: a lower-case line left beside the new upper-case one would be
	// a second, different value for the same variable, which the node refuses.
	var otherSpellings []string
	for _, line := range required {
		if line.operator && (line.key == "HTTPS_PROXY" || line.key == "NO_PROXY") {
			var dropped []string
			lines, dropped = withoutSetting(lines, strings.ToLower(line.key))
			otherSpellings = append(otherSpellings, dropped...)
		}
	}
	if len(added) == 0 && len(replaced) == 0 && len(otherSpellings) == 0 {
		return nil
	}
	if err := writeConfigurationFile(path, strings.Join(lines, "\n")+"\n"); err != nil {
		return fmt.Errorf("could not write %s to the configuration file %s: %w",
			strings.Join(append(added, replaced...), ", "), i.layout.EnvFile, err)
	}
	for _, key := range otherSpellings {
		i.say("Removed %s from %s: the proxy passed to this install replaces it, and two spellings of one variable are refused", key, i.layout.EnvFile)
	}
	if len(added) > 0 {
		i.say("Added the settings this release needs to %s: %s", i.layout.EnvFile, strings.Join(added, ", "))
	}
	for _, key := range replaced {
		if key == "DISTRIBUTION_BASE_URL" {
			i.say("Removed DISTRIBUTION_BASE_URL=%s from %s: this inference node downloads its updates from %s, "+
				"the same releases at their current address", config.RetiredDistributionBaseURL, i.layout.EnvFile,
				config.DefaultDistributionBaseURL)
			continue
		}
		for _, line := range required {
			if line.key == key {
				i.say("Set %s in %s to %s", key, i.layout.EnvFile, redaction.RedactSensitiveText(line.value, redaction.DefaultTextLimit))
			}
		}
	}
	return nil
}

// legacyConfigurationPath is the older config file's path under the
// installer's root; empty where the layout has no older place.
func (i *Installer) legacyConfigurationPath() string {
	if i.layout.LegacyEnvFile == "" {
		return ""
	}
	return i.path(i.layout.LegacyEnvFile)
}

// readableConfigurationPath is the config file to read the node's values
// from: the current one, or the older one when only that exists.
func (i *Installer) readableConfigurationPath() string {
	resolved, _, err := config.ResolveConfigurationFile(i.path(i.layout.EnvFile), i.legacyConfigurationPath())
	if err != nil {
		// A file that cannot even be inspected is read at its current path,
		// where the read fails with the path and the reason the caller shows.
		return i.path(i.layout.EnvFile)
	}
	return resolved
}

// adoptLegacyConfiguration writes the config file from the older one when
// only the older one exists: its values are the starting point, as an
// existing file's always were. The older file is left exactly as it is; the
// service reads it first and the new file second, so the new file wins and the
// two never disagree on a value the install wrote.
func (i *Installer) adoptLegacyConfiguration() error {
	legacy := i.legacyConfigurationPath()
	if legacy == "" {
		return nil
	}
	path := i.path(i.layout.EnvFile)
	resolved, usedLegacy, err := config.ResolveConfigurationFile(path, legacy)
	if err != nil {
		return err
	}
	if !usedLegacy {
		return nil
	}
	content, err := os.ReadFile(resolved) //nolint:gosec // the node's own earlier configuration file, named by the layout
	if err != nil {
		return fmt.Errorf("could not read the configuration file %s: %w", i.layout.LegacyEnvFile, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // the settings folder is traversed by the service account; the file inside is 0600
		return fmt.Errorf("could not create the configuration directory %s: %w", filepath.Dir(i.layout.EnvFile), err)
	}
	if err := writeConfigurationFile(path, string(content)); err != nil {
		return fmt.Errorf("could not write the configuration file %s from %s: %w", i.layout.EnvFile, i.layout.LegacyEnvFile, err)
	}
	i.say("Copied the settings from %s to %s; the older file stays as it is, and %s wins where both set a name",
		i.layout.LegacyEnvFile, i.layout.EnvFile, i.layout.EnvFile)
	return nil
}

// withoutSetting is lines without the ones that set key, and the key once for
// each removed line.
func withoutSetting(lines []string, key string) (kept, removed []string) {
	kept = make([]string, 0, len(lines))
	for _, line := range lines {
		if settingKey(line) == key {
			removed = append(removed, key)
			continue
		}
		kept = append(kept, line)
	}
	return kept, removed
}

// writeConfigurationFile writes the file beside its destination and renames
// it into place, mode 0600: a crash never leaves a half-written
// configuration the service would start from.
func writeConfigurationFile(path, content string) error {
	staging := path + ".incoming"
	if err := os.WriteFile(staging, []byte(content), 0o600); err != nil { //nolint:gosec // the layout's configuration file path, rooted by the installer, never operator input
		return err
	}
	return os.Rename(staging, path)
}

// SetControlPlaneAddresses points the configuration file at the control
// plane machines at these addresses: the BOOTSTRAP_CONTROL_PLANE_ADDRESSES
// line is replaced (or added) with the addresses comma-separated, in the given
// order; every other line stays as the operator left it. Without a file it
// writes the first one. On macOS the service definition carries the addresses
// too, so it is rewritten from the file.
func (i *Installer) SetControlPlaneAddresses(controlPlaneAddresses []string) error {
	if err := i.adoptLegacyConfiguration(); err != nil {
		return err
	}
	path := i.path(i.layout.EnvFile)
	content, err := os.ReadFile(path) //nolint:gosec // the node's own configuration file, named by the layout
	if errors.Is(err, fs.ErrNotExist) {
		_, err := i.WriteConfiguration(controlPlaneAddresses, "", ForwardProxy{})
		return err
	}
	if err != nil {
		return fmt.Errorf("could not read the configuration file %s: %w", i.layout.EnvFile, err)
	}
	value := strings.Join(controlPlaneAddresses, ",")
	line := "BOOTSTRAP_CONTROL_PLANE_ADDRESSES=" + value
	lines := strings.Split(strings.TrimRight(string(content), "\n"), "\n")
	replaced := false
	var previous []string
	for index, existing := range lines {
		if found, ok := strings.CutPrefix(existing, "BOOTSTRAP_CONTROL_PLANE_ADDRESSES="); ok {
			previous = append(previous, found)
			lines[index] = line
			replaced = true
		}
	}
	if !replaced {
		lines = append(lines, line)
	}
	if len(previous) == 1 && previous[0] == value {
		i.say("The control plane addresses in %s are already %s", i.layout.EnvFile, value)
		return nil
	}
	staging := path + ".incoming"
	if err := os.WriteFile(staging, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil { //nolint:gosec // the layout's configuration file path, rooted by the installer, never operator input
		return fmt.Errorf("could not write the configuration file %s: %w", i.layout.EnvFile, err)
	}
	if err := os.Rename(staging, path); err != nil {
		return fmt.Errorf("could not put the configuration file %s in place: %w", i.layout.EnvFile, err)
	}
	if len(previous) == 0 {
		i.say("Set the control plane addresses in %s to %s", i.layout.EnvFile, value)
	} else {
		i.say("Changed the control plane addresses in %s from %s to %s", i.layout.EnvFile, strings.Join(previous, ", "), value)
	}
	if i.layout.OS == "darwin" {
		return i.WriteServiceDefinitions()
	}
	return nil
}

// xmlEscape protects a value spliced into the plist: a raw & < > " in an
// address would make launchctl refuse the whole file with an opaque error.
func xmlEscape(value string) string {
	value = strings.ReplaceAll(value, "&", "&amp;")
	value = strings.ReplaceAll(value, "<", "&lt;")
	value = strings.ReplaceAll(value, ">", "&gt;")
	return strings.ReplaceAll(value, `"`, "&quot;")
}

// macOSServiceDefinition renders the launchd plist. EnvironmentVariables
// carries exactly the keys the macOS node consumes: the ones the env file
// always holds, the download mirror when the node was installed from one,
// and the forward proxy (HTTPS_PROXY, NO_PROXY) when the file names one.
func (i *Installer) macOSServiceDefinition(env map[string]string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n")
	b.WriteString(`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">` + "\n")
	b.WriteString("<plist version=\"1.0\">\n<dict>\n")
	fmt.Fprintf(&b, "  <key>Label</key><string>%s</string>\n", i.layout.ServiceLabel)
	b.WriteString("  <key>ProgramArguments</key>\n  <array>\n")
	fmt.Fprintf(&b, "    <string>%s</string>\n", xmlEscape(filepath.Join(i.layout.CurrentLink(), ProgramName)))
	b.WriteString("    <string>run</string>\n  </array>\n")
	b.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
	for _, key := range []string{"BOOTSTRAP_CONTROL_PLANE_ADDRESSES", "INFERENCE_NODE_DATA_DIRECTORY", "INFERENCE_NODE_CACHE_DIRECTORY", "VMAGENT_EXECUTABLE", "DISTRIBUTION_BASE_URL", "HTTPS_PROXY", "NO_PROXY"} {
		if value := env[key]; value != "" {
			fmt.Fprintf(&b, "    <key>%s</key><string>%s</string>\n", key, xmlEscape(value))
		}
	}
	b.WriteString("  </dict>\n")
	fmt.Fprintf(&b, "  <key>UserName</key><string>%s</string>\n", i.layout.ServiceAccount)
	b.WriteString("  <key>KeepAlive</key><true/>\n  <key>RunAtLoad</key><true/>\n")
	// Without these keys launchd discards the daemon's output, and a failed
	// start leaves no service log to point the operator at.
	fmt.Fprintf(&b, "  <key>StandardOutPath</key><string>%s</string>\n", xmlEscape(filepath.Join(i.layout.MacOSLogDir, "inference-node.out.log")))
	fmt.Fprintf(&b, "  <key>StandardErrorPath</key><string>%s</string>\n", xmlEscape(filepath.Join(i.layout.MacOSLogDir, "inference-node.err.log")))
	b.WriteString("</dict>\n</plist>\n")
	return b.String()
}

// machineIdentityHelper is the Linux oneshot that reads the SMBIOS and TPM
// facts the unprivileged node cannot, once per boot, into a file in root's
// runtime directory the service account's group can read. Every fact the
// machine did not answer stays empty; nothing is invented. It is written
// with its group name substituted (see linuxMachineIdentityHelper).
const machineIdentityHelper = `#!/usr/bin/env bash
# Collects the machine-identity facts that need privilege to read, for the
# unprivileged inference node service. Writes JSON to the path given as the
# only argument; every fact the machine did not answer is empty, never
# invented. Rerun at every boot by the machine identity service.
set -euo pipefail
out=$1
dmi_value() {
  local value
  value=$(cat "/sys/class/dmi/id/$1" 2>/dev/null || true)
  printf '%s' "$value"
}
json_escape() {
  local value
  value=${1//\\/\\\\}
  value=${value//\"/\\\"}
  printf '%s' "$value"
}
tpm_ek_public_key=""
if command -v tpm2_readpublic >/dev/null 2>&1; then
  for handle in 0x81010001 0x81010002; do
    key=$(tpm2_readpublic -c "$handle" -f pem -o /dev/stdout 2>/dev/null \
      | grep -v '^-----' | tr -d '\n' || true)
    if [ -n "$key" ]; then
      tpm_ek_public_key="$key"
      break
    fi
  done
fi
printf '{"product_uuid":"%s","product_serial":"%s","board_serial":"%s","chassis_serial":"%s","tpm_ek_public_key":"%s"}\n' \
  "$(json_escape "$(dmi_value product_uuid)")" \
  "$(json_escape "$(dmi_value product_serial)")" \
  "$(json_escape "$(dmi_value board_serial)")" \
  "$(json_escape "$(dmi_value chassis_serial)")" \
  "$(json_escape "$tpm_ek_public_key")" >"$out.incoming"
chmod 0640 "$out.incoming"
chown root:@SERVICE_GROUP@ "$out.incoming"
mv "$out.incoming" "$out"
`

// linuxMachineIdentityHelper is the helper with the layout's service group.
func (i *Installer) linuxMachineIdentityHelper() string {
	return strings.ReplaceAll(machineIdentityHelper, "@SERVICE_GROUP@", i.layout.ServiceGroup)
}

// linuxTmpfilesRule is the one rule that creates the runtime directory at
// every boot: root's, readable by the service account's group (L3). The two
// root services that write it (the machine identity collection and the
// container-admission-control) do not declare RuntimeDirectory= for it, so no two units
// compete over one directory and stopping one never removes it.
func (i *Installer) linuxTmpfilesRule() string {
	return fmt.Sprintf("# The inference node's runtime directory: the machine identity facts and\n"+
		"# the container-admission-control socket. Written by the inference node installer.\n"+
		"d %s 0750 root %s -\n", i.layout.RuntimeDirectory, i.layout.ServiceGroup)
}

// linuxUnits is every unit this platform's install writes: the root-run
// services' and the root updater's own, plus the inference node's, which
// names the journal group when the machine has it.
func (i *Installer) linuxUnits(journal journalGroupAnswer) map[string]string {
	units := i.rootUnits()
	units[i.layout.ServiceFile] = i.linuxNodeUnit(journal)
	return units
}

// rootUnits are the units of the services that run as root: the two that serve
// the inference node from a privileged position, and the three that make the
// root updater run at all. The root updater writes these from the release it just
// installed, because it carries the same rendering code the release was built
// with: a unit a release changes (a new hardening option, a new argument) reaches
// the machine that way, with nobody logging in
// (docs/architecture/inference-node-root-program-updates.md). The inference
// node's own unit is deliberately not in this list: which version of the node
// runs is the service account's to switch, and it is switched by exiting, not by
// a root process restarting it.
func (i *Installer) rootUnits() map[string]string {
	identity := fmt.Sprintf(`[Unit]
Description=onprem.ai machine identity collection
Before=%s

[Service]
Type=oneshot
ExecStart=%s %s
RemainAfterExit=yes

[Install]
WantedBy=multi-user.target
`, i.layout.ServiceLabel, i.layout.IdentityHelper, i.layout.MachineIdentityFile())
	engine, err := i.ContainerEngine()
	if err != nil {
		engine = config.EngineDocker
	}
	proxy := fmt.Sprintf(`[Unit]
Description=onprem.ai container admission control
After=%[4]s network-online.target systemd-tmpfiles-setup.service
Wants=network-online.target

[Service]
# Root: the proxy is the one deliberately-privileged component (it must
# reach the machine's Docker socket to forward); it hands its own listen
# socket to the %[2]s group, so the service account reaches a
# allowlist of Docker operations through that socket alone and never
# joins the docker group. The program lives in a directory only root may
# write. Its socket directory comes from the tmpfiles.d rule, not from
# RuntimeDirectory=, which the machine identity service would share.
# Before it forwards an image pull, it writes the machine's trusted
# certificate authorities into the engine's certs.d for the image's registry.
ExecStart=%[1]s -listen %[3]s -socket-group %[2]s -policy inference-node -docker-socket %[5]s -container-engine %[6]s
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`, i.layout.RootProgram("container-admission-control"), i.layout.ServiceGroup, i.layout.AdmissionControlSocket(),
		engine.StopOrderUnits(), engine.Socket(), engine)
	// The three units of the root updater. The request file is the only thing
	// that starts a run: the inference node writes it and nothing else, so the
	// account that writes it triggers an update by writing data in a directory it
	// owns and never by asking root to run something (L1).
	rootProgramsPath := fmt.Sprintf(`[Unit]
Description=onprem.ai root-run program update request

[Path]
# Watching this one file is the only thing that starts an update of the programs
# that run as root. The inference node writes it in a directory it owns, and the
# request inside is data root reads, never something root runs.
PathChanged=%[1]s
Unit=%[2]s

[Install]
WantedBy=multi-user.target
`, i.layout.RootProgramsRequestFile, filepath.Base(i.layout.RootProgramsUnitFile))
	rootPrograms := fmt.Sprintf(`[Unit]
Description=onprem.ai root-run program update
# The version kept beside this one is started for a run that wrote no answer at
# all. An answer this program wrote is an answer from this version, including a
# refusal, and starting another version over a request it already answered would
# run an install again on a decision already made.
OnFailure=%[2]s

[Service]
Type=oneshot
User=root
# Longer than the two minutes the inference node waits for its answer
# (docs/architecture/inference-node-root-program-updates.md): a release that
# downloads slowly must not be stopped partway by the default start timeout,
# which is the one thing that would leave the request unanswered. A [Service]
# setting: systemd ignores it in [Unit].
TimeoutStartSec=5min
# No sandboxing options, the same as the container admission control's unit and the machine
# identity collection's, which also run as root. This program writes root's own
# program directory, these unit files, root's record of the installed release and
# root's own cache, and hands its answer to the service account's group in the
# runtime directory; what plays the part a sandbox plays elsewhere is that it
# trusts the request as a request only and fetches and hashes every byte it
# installs itself.
ExecStart=%[1]s
`, i.layout.RootProgram("update-root-programs"), filepath.Base(i.layout.RootProgramsPreviousUnitFile))
	rootProgramsPrevious := fmt.Sprintf(`[Unit]
Description=onprem.ai root-run program update by the version kept before this one

[Service]
Type=oneshot
User=root
# The same request, read from the same file: what differs is the version of this
# program answering it. It has no OnFailure= of its own, because there is no
# older version to fall back to and starting itself again would be a loop rather
# than a fallback.
ExecStart=%s
`, i.layout.PreviousRootProgram("update-root-programs"))
	// The two units of directory-preparation. The same pattern as the root
	// updater's: the request file is the only thing that starts a run, and the
	// request names a path and nothing else; the owner is named here, in a unit
	// only root may write.
	directoryPreparationPath := fmt.Sprintf(`[Unit]
Description=onprem.ai model weights directory preparation request

[Path]
# Watching this one file is the only thing that starts directory-preparation.
# The inference node writes it in a directory it owns, and the request inside is
# data root reads: one path, never an owner, a mode or a command.
PathChanged=%[1]s
Unit=%[2]s

[Install]
WantedBy=multi-user.target
`, i.layout.DirectoryPreparationRequestFile, filepath.Base(i.layout.DirectoryPreparationUnitFile))
	directoryPreparation := fmt.Sprintf(`[Unit]
Description=onprem.ai model weights directory preparation

[Service]
Type=oneshot
User=root
# The mode of every directory it creates is set on the directory itself; the
# umask only keeps a missed one from being wider than the parents it sits in.
UMask=0022
# The inference node waits two minutes for the answer, so a run is stopped
# well before: root never acts after the node has answered "nothing changed".
TimeoutStartSec=90s
# No sandboxing options, like the other root programs' units: it creates
# directories anywhere outside the machine's system trees, gives them to the
# service account and records an SELinux rule, which a sandbox would forbid.
# What plays a sandbox's part is that it opens every path component without
# following a link, refuses another account's data, and reads the request as
# one path only.
ExecStart=%[1]s -policy inference-node -request %[2]s -result %[3]s -owner %[4]s
`, i.layout.RootProgram("directory-preparation"), i.layout.DirectoryPreparationRequestFile,
		i.layout.DirectoryPreparationResultFile, i.layout.ServiceAccount)
	units := map[string]string{
		i.layout.DirectoryPreparationPathUnitFile: directoryPreparationPath,
		i.layout.DirectoryPreparationUnitFile:     directoryPreparation,
		i.layout.IdentityUnitFile:                 identity,
		i.layout.AdmissionControlUnitFile:         proxy,
		i.layout.RootProgramsPathUnitFile:         rootProgramsPath,
		i.layout.RootProgramsUnitFile:             rootPrograms,
		i.layout.RootProgramsPreviousUnitFile:     rootProgramsPrevious,
	}
	if i.layout.ContainerDirectoriesUnitFile != "" {
		units[i.layout.ContainerDirectoriesUnitFile] = i.containerDirectoriesUnit()
	}
	if i.layout.CrashKernelLogUnitFile != "" {
		units[i.layout.CrashKernelLogUnitFile] = i.crashKernelLogUnit()
	}
	return units
}

// containerDirectoriesUnit runs directory-preparation before every start of the
// inference node, for the directories the node's containers read
// (ContainerReadDirectories): the reader group exists, and each directory is
// the service account's and the reader group's, 2750, with what the account
// keeps inside shared with the group, and carries the label containers may
// read when the node starts, whatever emptied or made it since (a removal of
// the node's data, a directory made again by hand, an earlier release that
// wrote the files for the account alone). A file the node writes into one
// afterwards inherits the group and the label (L6).
//
// The node's own unit is never written by a software update, so this unit
// pulls itself in: WantedBy= the node's unit, enabled by the install and by an
// update's units step, and Before= it, so it runs first at every start, an
// automatic restart included. Wanted, not required: a failure here is in its
// own log and the node still starts, as it did before this unit existed.
func (i *Installer) containerDirectoriesUnit() string {
	node := filepath.Base(i.layout.ServiceFile)
	arguments := []string{"-policy", "inference-node", "-area", i.layout.DataDirectory, "-owner", i.layout.ServiceAccount}
	for _, directory := range ContainerReadDirectories(i.layout.DataDirectory) {
		arguments = append(arguments, "-container-directory", directory)
	}
	return fmt.Sprintf(`[Unit]
Description=onprem.ai inference node: prepare the directories its containers read
Before=%[1]s

[Service]
Type=oneshot
User=root
UMask=0022
# No sandboxing options, like directory-preparation's other unit: it gives
# directories to the service account and sets their SELinux label, which a
# sandbox would forbid. The directories are named here, in a unit root wrote;
# the program refuses one outside the data directory and never follows a link.
ExecStart=%[2]s %[3]s

[Install]
WantedBy=%[1]s
`, node, i.layout.RootProgram("directory-preparation"), strings.Join(arguments, " "))
}

// containerDirectoriesEnabled says whether the container directories unit is
// enabled: the node's unit wants it.
func (i *Installer) containerDirectoriesEnabled() bool {
	return i.wantedByNode(i.layout.ContainerDirectoriesUnitFile)
}

// linuxNodeUnit is the inference node's own unit: the service account's process,
// restarted by exiting when a software update switches versions. It names the
// journal group as a supplementary group only where the machine has it:
// systemd refuses to start a unit that names a missing group.
func (i *Installer) linuxNodeUnit(journal journalGroupAnswer) string {
	node := fmt.Sprintf(`[Unit]
Description=onprem.ai inference node
After=%[6]s %[7]s network-online.target
Wants=network-online.target %[7]s

[Service]
User=%[1]s
Group=%[2]s
%[10]s%[3]s
ExecStart=%[9]s run
# systemd creates the data and cache directories at every start and gives
# them back to the service account, recursively, when their owner is wrong.
StateDirectory=%[5]s
StateDirectoryMode=0750
CacheDirectory=%[8]s
CacheDirectoryMode=0750
# ProtectSystem=full, never strict: strict would make /var and /opt
# read-only but for the paths listed here, and a cached file set directory
# moved from the control plane must stay writable without a root edit.
ProtectSystem=full
# Restart=always, not on-failure: the software update switches versions by
# exiting cleanly (restart-by-exit) and relies on the service manager
# starting the node again from the new version through the current symlink.
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
`, i.layout.ServiceAccount, i.layout.ServiceGroup, i.environmentFileLines(), i.layout.CurrentLink(),
		systemdDirectoryName(i.layout.DataDirectory, "/var/lib"), filepath.Base(i.layout.AdmissionControlUnitFile), filepath.Base(i.layout.IdentityUnitFile),
		systemdDirectoryName(i.layout.CacheDirectory, "/var/cache"),
		filepath.Join(i.layout.CurrentLink(), ProgramName), supplementaryGroupsLine(journal))
	return node
}

// environmentFileLines are the unit's EnvironmentFile= lines: the older
// config file first, then the current one, both optional (the "-"), so the
// current file wins for every name it sets and a node with only the older file
// keeps working. systemd reads the lines in order, the later value wins.
func (i *Installer) environmentFileLines() string {
	var lines []string
	if i.layout.LegacyEnvFile != "" {
		lines = append(lines, "EnvironmentFile=-"+i.layout.LegacyEnvFile)
	}
	lines = append(lines, "EnvironmentFile=-"+i.layout.EnvFile)
	return strings.Join(lines, "\n")
}

// systemdDirectoryName is a directory's name relative to the base systemd
// resolves StateDirectory= against: onprem-ai/inference-node for
// /var/lib/onprem-ai/inference-node, and CacheDirectory= against /var/cache.
func systemdDirectoryName(path, base string) string {
	relative, err := filepath.Rel(base, path)
	if err != nil {
		return path
	}
	return relative
}

// WriteServiceDefinitions writes the platform's service files.
func (i *Installer) WriteServiceDefinitions() error {
	i.say("Writing the service definitions")
	switch i.layout.OS {
	case "linux":
		if err := writeFile(i.path(i.layout.IdentityHelper), []byte(i.linuxMachineIdentityHelper()), 0o755); err != nil {
			return err
		}
		if err := writeFile(i.path(i.layout.TmpfilesFile), []byte(i.linuxTmpfilesRule()), 0o644); err != nil {
			return err
		}
		// The journal group is asked once, here, where the node's unit is
		// rendered: the only step that writes it.
		journal := i.journalGroup(context.Background())
		i.sayJournalGroupMissing(journal)
		return i.writeUnits(i.linuxUnits(journal))
	case "darwin":
		env := readEnvFile(i.readableConfigurationPath())
		// LaunchDaemons plists must be root-owned with no group or world
		// write; launchctl enforces this.
		return writeFile(i.path(i.layout.ServiceFile), []byte(i.macOSServiceDefinition(env)), 0o644)
	default:
		return defect("unsupported-operating-system", "no service definition exists for %s", i.layout.OS)
	}
}

// writeUnits puts each unit's definition where the service manager reads it.
// A unit file is world-readable: it names no secret, and the service manager
// refuses to load one it cannot read.
func (i *Installer) writeUnits(units map[string]string) error {
	for path, content := range units {
		if err := writeFile(i.path(path), []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// WriteRootServiceUnits writes the units of the services that run as root: the
// container admission control, the machine identity collection, and the root updater's own
// path unit and services. The root updater calls it with the release it just put
// in place, so a unit a release changes reaches the machine through the update
// and not through a person. The inference node's own unit is not among these:
// which version of the node runs is the service account's to switch, and it
// switches it by exiting, not by a program running as root restarting it.
func (i *Installer) WriteRootServiceUnits() error {
	if i.layout.OS != "linux" {
		return defect("unsupported-operating-system", "no service that runs as root is defined for %s", i.layout.OS)
	}
	i.say("Writing the units of the services that run as root")
	return i.writeUnits(i.rootUnits())
}

// writeFile writes a root-owned file through a temporary name in its own
// directory and renames it there (L5): a running program is replaced, never
// truncated in place, and the file takes the label of the directory it is in.
func writeFile(path string, content []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // system service directories (/etc/systemd/system, /etc/tmpfiles.d, /Library/LaunchDaemons, /opt/onprem-ai/libexec) are world-traversable by convention
		return fmt.Errorf("could not create %s: %w", filepath.Dir(path), err)
	}
	incoming, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".incoming*")
	if err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	name := incoming.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := incoming.Write(content); err != nil {
		_ = incoming.Close()
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := incoming.Chmod(mode); err != nil {
		_ = incoming.Close()
		return fmt.Errorf("could not set the mode of %s: %w", path, err)
	}
	if err := incoming.Close(); err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("could not put %s in place: %w", path, err)
	}
	return nil
}

// InstallRootProgram installs one program that runs as root into the
// directory only root may write (L1, L4), from bytes the caller already
// verified. It is written under a temporary name in that directory and
// renamed there (L5).
func (i *Installer) InstallRootProgram(name string, body []byte) error {
	if i.layout.LibexecDirectory == "" {
		return defect("unsupported-operating-system", "no directory for programs that run as root exists for %s", i.layout.OS)
	}
	if err := os.MkdirAll(i.path(i.layout.LibexecDirectory), 0o755); err != nil { //nolint:gosec // root's program directory, world-traversable so the services can be started
		return fmt.Errorf("could not create %s: %w", i.layout.LibexecDirectory, err)
	}
	return writeFile(i.path(i.layout.RootProgram(name)), body, 0o755)
}

// selinuxEnabled is the machine's own answer to whether it runs SELinux
// (enforcing or permissive): the kernel exposes /sys/fs/selinux/enforce exactly
// then. It is what an Installer uses when its dependencies do not answer, so
// that a caller that is standing in for a machine answers once, in one place,
// instead of each caller probing the kernel it is not running on.
var selinuxEnabled = func() bool {
	_, err := os.Stat("/sys/fs/selinux/enforce")
	return err == nil
}

// RestoreRootProgramLabels gives the programs root runs their default
// SELinux label (bin_t, which the policy assigns to /opt/<anything>/libexec)
// on a machine with SELinux. A file root writes keeps the label of the
// process that wrote it, not the label the policy names for its path, and
// systemd may only start service programs labelled bin_t
// (docs/architecture/inference-node-file-layout.md, L4). Nothing to do
// without SELinux.
func (i *Installer) RestoreRootProgramLabels(ctx context.Context) error {
	if i.layout.OS != "linux" || i.layout.LibexecDirectory == "" || !i.selinuxEnabled() {
		return nil
	}
	if output, err := i.run(ctx, "restorecon", "-R", i.path(i.layout.LibexecDirectory)); err != nil {
		return defect("root-program-labels-not-restored", "restoring the SELinux labels of %s with 'restorecon -R %s' failed: %s",
			i.layout.LibexecDirectory, i.layout.LibexecDirectory, commandReason(output, err))
	}
	return nil
}

// selinuxEnabled is this installer's answer to whether the machine runs
// SELinux: the dependency when the caller is answering for a machine it is
// not (a root updater restoring the labels of the programs it just put in
// place has the same question and no way to ask it of the machine it runs on
// from inside a test), and the kernel's switch otherwise.
func (i *Installer) selinuxEnabled() bool {
	if i.deps.SELinuxEnabled != nil {
		return i.deps.SELinuxEnabled()
	}
	return selinuxEnabled()
}

// CreateRuntimeDirectory applies the tmpfiles.d rule now, so the runtime
// directory exists before the services that use it start for the first
// time; at every later boot systemd applies it on its own.
func (i *Installer) CreateRuntimeDirectory(ctx context.Context) error {
	if i.layout.OS != "linux" {
		return nil
	}
	if output, err := i.run(ctx, "systemd-tmpfiles", "--create", i.path(i.layout.TmpfilesFile)); err != nil {
		return defect("runtime-directory-not-created", "creating %s with 'systemd-tmpfiles --create %s' failed: %s",
			i.layout.RuntimeDirectory, i.layout.TmpfilesFile, commandReason(output, err))
	}
	return nil
}

func (i *Installer) systemctlChange(ctx context.Context, args ...string) error {
	if output, err := i.run(ctx, "systemctl", args...); err != nil {
		return defect("systemctl-step-failed", "the systemctl step 'systemctl %s' failed: %s", strings.Join(args, " "), commandReason(output, err))
	}
	return nil
}

// enableRootProgramsWatcher asks the service manager to watch the request file and
// start the root updater at it, so that a node can have a program that runs as root
// replaced without anyone logging in. It is asked only of a machine that has that
// program: the watcher starts the service whose program it is, and a release older
// than the root updater ships none, so its watcher would watch a request that
// nothing on this machine can answer.
func (i *Installer) enableRootProgramsWatcher(ctx context.Context) error {
	if i.rootProgramInstalled("update-root-programs") {
		if err := i.systemctlChange(ctx, "enable", "--now", filepath.Base(i.layout.RootProgramsPathUnitFile)); err != nil {
			return err
		}
	}
	return i.enableDirectoryPreparationWatcher(ctx)
}

// StartRootRequestWatchers makes the service manager read the units just
// written and starts the watchers of the root programs this release brings
// (directory-preparation's). It is what a release's own --write-units step
// runs: the root updater of the release before it reloads and restarts only
// the services it knew, so a watcher it never heard of would otherwise stay
// disabled until someone enables it by hand. A watcher already enabled is left
// as it is, and then the service manager is asked nothing.
func (i *Installer) StartRootRequestWatchers(ctx context.Context) error {
	if i.layout.OS != "linux" {
		return nil
	}
	preparation := i.layout.DirectoryPreparationPathUnitFile != "" && i.rootProgramInstalled("directory-preparation") &&
		(!i.linuxWatcherEnabled(i.layout.DirectoryPreparationPathUnitFile) ||
			(i.layout.ContainerDirectoriesUnitFile != "" && !i.containerDirectoriesEnabled()))
	// The crash kernel log unit runs /bin/sh, no program of a release, so it
	// is enabled on every machine whose node's unit does not want it yet.
	crashKernelLog := i.layout.CrashKernelLogUnitFile != "" && !i.wantedByNode(i.layout.CrashKernelLogUnitFile)
	if !preparation && !crashKernelLog {
		return nil
	}
	if err := i.systemctlChange(ctx, "daemon-reload"); err != nil {
		return err
	}
	if preparation {
		if err := i.enableDirectoryPreparationWatcher(ctx); err != nil {
			return err
		}
	}
	return i.enableCrashKernelLogUnit(ctx)
}

// linuxWatcherEnabled says whether a unit is enabled for boot: the service
// manager's link in multi-user.target.wants is there. It is a predicate probe:
// a missing link is the answer "not enabled", whatever the stat said.
func (i *Installer) linuxWatcherEnabled(unitFile string) bool {
	_, err := os.Lstat(i.path(filepath.Join(filepath.Dir(unitFile), "multi-user.target.wants", filepath.Base(unitFile))))
	return err == nil
}

// enableDirectoryPreparationWatcher starts watching the request to prepare a
// model weights directory, on a machine that has directory-preparation: a
// release older than it ships none, and its watcher would watch a request
// nothing on this machine can answer.
//
// A machine can hold the program without its units: a manual update run by
// the program of a release before directory-preparation (sudo onprem-ai-node
// update on a 5.5 node) installs every program the new release names, and
// writes only the units it knows itself. Enabling a unit that does not exist
// fails, which would fail the command that asked (onprem-ai-node start), so
// the two units are written here first, from this release's own rendering,
// and the service manager reads them before the watcher is enabled. Every
// path that starts the watchers comes through here, so the next start or
// update repairs such a machine.
func (i *Installer) enableDirectoryPreparationWatcher(ctx context.Context) error {
	if i.layout.DirectoryPreparationPathUnitFile == "" || !i.rootProgramInstalled("directory-preparation") {
		return nil
	}
	missing := map[string]string{}
	units := i.rootUnits()
	for _, unit := range []string{i.layout.DirectoryPreparationPathUnitFile, i.layout.DirectoryPreparationUnitFile, i.layout.ContainerDirectoriesUnitFile} {
		if unit == "" {
			continue
		}
		if _, err := os.Stat(i.path(unit)); err != nil {
			missing[unit] = units[unit]
		}
	}
	if len(missing) > 0 {
		i.say("Writing the units of directory-preparation, which this machine's earlier update did not write")
		if err := i.writeUnits(missing); err != nil {
			return err
		}
		if err := i.systemctlChange(ctx, "daemon-reload"); err != nil {
			return err
		}
	}
	if err := i.systemctlChange(ctx, "enable", "--now", filepath.Base(i.layout.DirectoryPreparationPathUnitFile)); err != nil {
		return err
	}
	if i.layout.ContainerDirectoriesUnitFile == "" {
		return nil
	}
	// --now prepares the directories at once, so an update fixes a label
	// before the node's next start too; enabled, the unit runs before every
	// start of the node from here on.
	return i.systemctlChange(ctx, "enable", "--now", filepath.Base(i.layout.ContainerDirectoriesUnitFile))
}

// rootProgramInstalled says whether one program that runs as root is on this
// machine. It is a predicate probe: a stat's failure is the answer that the file
// is not there, and no operator action depends on why. An install of a release
// older than a program this release has is the ordinary case, and the service
// that would run that program is then a service this machine does not have.
func (i *Installer) rootProgramInstalled(name string) bool {
	_, err := os.Stat(i.path(i.layout.RootProgram(name)))
	return err == nil
}

// StartService loads and starts the node's service so the health gate can
// judge the version this install laid down.
func (i *Installer) StartService(ctx context.Context) error {
	switch i.layout.OS {
	case "linux":
		if err := i.systemctlChange(ctx, "daemon-reload"); err != nil {
			return err
		}
		if err := i.CreateRuntimeDirectory(ctx); err != nil {
			return err
		}
		if i.rootProgramInstalled("container-admission-control") {
			if err := i.systemctlChange(ctx, "enable", "--now", filepath.Base(i.layout.AdmissionControlUnitFile)); err != nil {
				return err
			}
		}
		if err := i.systemctlChange(ctx, "enable", "--now", filepath.Base(i.layout.IdentityUnitFile)); err != nil {
			return err
		}
		// The watcher that answers a request to replace a program running as root
		// comes up before the inference node's own service: the node writes its
		// request as soon as an update needs one, and a request written while
		// nothing watches it would wait for the next boot for its answer.
		if err := i.enableRootProgramsWatcher(ctx); err != nil {
			return err
		}
		// Before the node's own start, so the node's first start after a
		// kernel panic already finds the kdump kernel log handed over.
		if err := i.enableCrashKernelLogUnit(ctx); err != nil {
			return err
		}
		// Predicates stay bare: is-active's nonzero status is an answer. An
		// already-running service keeps its old process through enable
		// --now, so it is restarted explicitly to judge the new version.
		if _, err := i.run(ctx, "systemctl", "is-active", "--quiet", i.layout.ServiceLabel); err == nil {
			return i.systemctlChange(ctx, "restart", i.layout.ServiceLabel)
		}
		return i.systemctlChange(ctx, "enable", "--now", i.layout.ServiceLabel)
	case "darwin":
		// A teardown still running after the wait is not refused here: the
		// bootstrap below then fails with launchd's own reason, which is
		// the more specific message.
		if _, err := i.bootoutAndWait(ctx); err != nil {
			return err
		}
		// StopService disabled the service so it stays stopped after a
		// reboot; launchd refuses to load a disabled service.
		if output, err := i.run(ctx, "launchctl", "enable", "system/"+i.layout.ServiceLabel); err != nil {
			return defect("launchd-enable-failed", "enabling the service in launchd failed: %s", commandReason(output, err))
		}
		if output, err := i.run(ctx, "launchctl", "bootstrap", "system", i.path(i.layout.ServiceFile)); err != nil {
			return defect("launchd-bootstrap-failed", "loading the service definition into launchd failed: %s", commandReason(output, err))
		}
		return nil
	default:
		return defect("unsupported-operating-system", "no service control exists for %s", i.layout.OS)
	}
}

// bootoutAndWait unloads the launchd service and waits for the teardown.
// bootout is asynchronous: a bootstrap of the same label issued before the
// teardown completes fails with 'Bootstrap failed: 5: Input/output error'
// (observed on macOS 26.4.1, install-compatibility.md). bootout's own exit
// status is not read: a label that is not loaded is the state this step
// wants. print stops answering once the teardown is done; a service that
// was never loaded never enters the loop. It reports whether the teardown
// finished within the wait.
func (i *Installer) bootoutAndWait(ctx context.Context) (bool, error) {
	label := "system/" + i.layout.ServiceLabel
	_, _ = i.run(ctx, "launchctl", "bootout", label)
	for attempt := 1; attempt <= 10; attempt++ {
		if !i.launchdLists(ctx, label) {
			return true, nil
		}
		if err := i.deps.Sleep(ctx, time.Second); err != nil {
			return false, err
		}
	}
	return false, nil
}

// launchdLists is a predicate probe: print's non-zero exit is launchd's
// answer that the label is not loaded, and no operator action depends on
// its reason.
func (i *Installer) launchdLists(ctx context.Context, label string) bool {
	_, err := i.run(ctx, "launchctl", "print", label)
	return err == nil
}

// StopService stops the node and the services installed beside it and
// keeps them from starting again, also after a reboot: on Linux the node, the
// container admission control, the machine identity unit and the watcher that
// answers a request to replace a program running as root are disabled and
// stopped; on macOS the launchd service is unloaded and disabled. A unit that
// does not exist counts as stopped, so a partial uninstall can be run again.
// StartService undoes it.
func (i *Installer) StopService(ctx context.Context) error {
	switch i.layout.OS {
	case "linux":
		// The two oneshot units of the root updater are not disabled here: they
		// name no [Install] section, so there is nothing to take away from a
		// boot, and cutting short a run that is in the middle of replacing a
		// program that runs as root is the one thing a root program update must
		// not suffer. Their watcher is above them and it is disabled, and their
		// unit files are removed with every other path the uninstall lists.
		for _, unit := range []string{i.layout.ServiceLabel, filepath.Base(i.layout.AdmissionControlUnitFile),
			filepath.Base(i.layout.IdentityUnitFile), filepath.Base(i.layout.RootProgramsPathUnitFile),
			filepath.Base(i.layout.DirectoryPreparationPathUnitFile), filepath.Base(i.layout.ContainerDirectoriesUnitFile),
			filepath.Base(i.layout.CrashKernelLogUnitFile)} {
			// A unit that was never installed is the state this step wants;
			// the definition file decides, not systemctl's exit status.
			if !i.linuxUnitInstalled(unit) {
				continue
			}
			if err := i.systemctlChange(ctx, "disable", "--now", unit); err != nil {
				return err
			}
		}
		return nil
	case "darwin":
		stopped, err := i.bootoutAndWait(ctx)
		if err != nil {
			return err
		}
		if !stopped {
			label := "system/" + i.layout.ServiceLabel
			return expected("launchd-bootout-stuck",
				"the inference node service was asked to stop, but macOS still lists it as loaded after 10 seconds. Check it with 'sudo launchctl print %s', then run the command again.",
				label)
		}
		if output, err := i.run(ctx, "launchctl", "disable", "system/"+i.layout.ServiceLabel); err != nil {
			return defect("launchd-disable-failed", "disabling the service in launchd, so it stays stopped after a restart of this machine, failed: %s",
				commandReason(output, err))
		}
		return nil
	default:
		return defect("unsupported-operating-system", "no service control exists for %s", i.layout.OS)
	}
}

// linuxUnitInstalled says whether the unit's definition is on disk. An empty
// name is not a unit the service manager can be asked about: a layout that
// installs no such unit leaves its field empty.
func (i *Installer) linuxUnitInstalled(unit string) bool {
	if unit == "" {
		return false
	}
	path := filepath.Join(filepath.Dir(i.layout.ServiceFile), unit)
	_, err := os.Stat(i.path(path))
	return err == nil
}

// RestartService restarts the node after a rollback.
func (i *Installer) RestartService(ctx context.Context) error {
	switch i.layout.OS {
	case "linux":
		return i.systemctlChange(ctx, "restart", i.layout.ServiceLabel)
	case "darwin":
		if output, err := i.run(ctx, "launchctl", "kickstart", "-k", "system/"+i.layout.ServiceLabel); err != nil {
			return defect("launchd-kickstart-failed", "restarting the service through launchd failed: %s", commandReason(output, err))
		}
		return nil
	default:
		return defect("unsupported-operating-system", "no service control exists for %s", i.layout.OS)
	}
}

// ReloadAndRestartRootServices makes the service manager read the unit
// definitions that were just written, and restarts the two services that run
// as root so they are running the programs now installed: the container admission control
// and the machine identity collection. The reload comes first, because the
// manager restarts what its own reading of the units says, not what was on disk
// before. The inference node's own service is never restarted here: which
// version of the node runs, and when, is the service account's to decide
// (docs/architecture/inference-node-root-program-updates.md, steps 5 and 6).
func (i *Installer) ReloadAndRestartRootServices(ctx context.Context) error {
	if i.layout.OS != "linux" {
		return defect("unsupported-operating-system", "no service that runs as root is defined for %s", i.layout.OS)
	}
	if err := i.systemctlChange(ctx, "daemon-reload"); err != nil {
		return err
	}
	for _, unit := range []string{filepath.Base(i.layout.AdmissionControlUnitFile), filepath.Base(i.layout.IdentityUnitFile)} {
		if err := i.systemctlChange(ctx, "restart", unit); err != nil {
			return err
		}
	}
	// A release can bring a root program with a watcher of its own: the update
	// starts that watcher, or the program's request would wait for a person.
	// Enabling an enabled watcher changes nothing.
	if err := i.enableDirectoryPreparationWatcher(ctx); err != nil {
		return err
	}
	return i.enableCrashKernelLogUnit(ctx)
}

// ServiceLogExcerpt is the bounded log excerpt shown when the health gate
// fails, with the command that continues the story. Best effort: this
// runs on an already-failing path and must never mask the failure.
func (i *Installer) ServiceLogExcerpt(ctx context.Context) string {
	switch i.layout.OS {
	case "linux":
		output, _ := i.run(ctx, "journalctl", "-u", i.layout.ServiceLabel, "-n", "30", "--no-pager")
		return output
	case "darwin":
		var b strings.Builder
		b.WriteString("The last lines of the service log:\n")
		if content, err := os.ReadFile(i.path(filepath.Join(i.layout.MacOSLogDir, "inference-node.err.log"))); err == nil && len(content) > 0 {
			lines := strings.Split(strings.TrimRight(string(content), "\n"), "\n")
			if len(lines) > 30 {
				lines = lines[len(lines)-30:]
			}
			b.WriteString(strings.Join(lines, "\n") + "\n")
		} else {
			b.WriteString("(the service log file is still empty)\n")
		}
		if output, err := i.run(ctx, "log", "show", "--last", "5m", "--predicate", `process == "`+ProgramName+`"`, "--style", "compact"); err == nil {
			lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
			if len(lines) > 20 {
				lines = lines[len(lines)-20:]
			}
			b.WriteString(strings.Join(lines, "\n") + "\n")
		}
		b.WriteString(`More of the system log: log show --last 30m --predicate 'process == "` + ProgramName + `"'` + "\n")
		return b.String()
	default:
		return ""
	}
}
