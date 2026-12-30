package controlplane

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Machine is this machine's filesystem as the steps see it: a root the tests
// point at a scratch directory, and the change of a file's owner, which only
// root may make.
type Machine struct {
	// Root is prefixed to every path; "" is the real filesystem.
	Root string
	// Chown changes a file's owner; nil is os.Lchown.
	Chown func(path string, uid, gid int) error
	// Owner reads a file's owner; nil reads it from the file system. A test
	// whose Chown records owners instead of setting them answers from them.
	Owner func(path string) (int, bool)
	// OperatingSystem is the operating system the machine runs, as
	// runtime.GOOS names it; empty is runtime.GOOS. The tests set linux to
	// run the steps only a Linux machine takes (the container engine's
	// certs.d files) on any machine.
	OperatingSystem string
	// PortHolder says which program listens on a port of this machine; nil
	// asks the system, and a scratch machine (Root) has none.
	PortHolder func(port int) (holder string, taken bool)
}

// operatingSystem is the operating system the machine runs.
func (m Machine) operatingSystem() string {
	if m.OperatingSystem != "" {
		return m.OperatingSystem
	}
	return runtime.GOOS
}

// displayPath is path as the operator finds it on the machine: absolute, the
// tests' scratch root left out.
func (m Machine) displayPath(path string) string { return path }

// Path is path on this machine, under Root for the tests.
func (m Machine) Path(path string) string { return m.path(path) }

func (m Machine) path(path string) string {
	if m.Root == "" {
		return path
	}
	return filepath.Join(m.Root, path)
}

func (m Machine) chown(path string, uid int) error {
	chown := m.Chown
	if chown == nil {
		chown = os.Lchown
	}
	if err := chown(m.path(path), uid, uid); err != nil {
		return fmt.Errorf("could not give %s to user id %d: %w", path, uid, err)
	}
	return nil
}

// Exists says whether path exists (a link counts, followed or not).
func (m Machine) Exists(path string) bool {
	_, err := os.Lstat(m.path(path))
	return err == nil
}

// ReadFile reads path.
func (m Machine) ReadFile(path string) ([]byte, error) {
	return os.ReadFile(m.path(path)) //nolint:gosec // a path of the install directory or one the operator named
}

// WriteFile writes path whole and durably: staged in a file of its own beside
// it (a unique name, so two writers never share one), flushed to the disk,
// renamed into place, and the directory flushed too. No reader ever sees half
// a file, and after a power loss the path holds the old content or the new,
// never an empty file.
func (m Machine) WriteFile(path string, content []byte, mode fs.FileMode) error {
	full := m.path(path)
	directory := filepath.Dir(full)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return fmt.Errorf("could not create %s: %w", filepath.Dir(path), err)
	}
	staged, err := os.CreateTemp(directory, "."+filepath.Base(full)+".*.tmp")
	if err != nil {
		return fmt.Errorf("could not write %s: %w", path, err)
	}
	stagedName := staged.Name()
	discard := func(err error) error {
		return errors.Join(err, staged.Close(), removeIfPresent(stagedName))
	}
	if _, err := staged.Write(content); err != nil {
		return discard(fmt.Errorf("could not write %s: %w", path, err))
	}
	// CreateTemp makes the file 0600; the mode is the file's, exactly.
	if err := staged.Chmod(mode); err != nil {
		return discard(fmt.Errorf("could not set the mode of %s: %w", path, err))
	}
	if err := staged.Sync(); err != nil {
		return discard(fmt.Errorf("could not write %s to the disk: %w", path, err))
	}
	if err := staged.Close(); err != nil {
		return errors.Join(fmt.Errorf("could not write %s: %w", path, err), removeIfPresent(stagedName))
	}
	if err := os.Rename(stagedName, full); err != nil {
		return errors.Join(fmt.Errorf("could not write %s: %w", path, err), removeIfPresent(stagedName))
	}
	if err := syncDirectory(directory); err != nil {
		return fmt.Errorf("could not write %s to the disk: %w", path, err)
	}
	return nil
}

// syncDirectory flushes a directory's entries, so a rename in it survives a
// power loss.
func syncDirectory(directory string) error {
	handle, err := os.Open(directory) //nolint:gosec // a directory of the install directory
	if err != nil {
		return err
	}
	return errors.Join(handle.Sync(), handle.Close())
}

func removeIfPresent(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// Directory creates path with mode, setting the mode on an existing one too.
func (m Machine) Directory(path string, mode fs.FileMode) error {
	full := m.path(path)
	if err := os.MkdirAll(full, mode); err != nil {
		return fmt.Errorf("could not create %s: %w", path, err)
	}
	if err := os.Chmod(full, mode); err != nil {
		return fmt.Errorf("could not set the mode of %s: %w", path, err)
	}
	return nil
}

// Secret is one secret file of the install directory.
type Secret struct {
	Name string
	// Owner is the user id of the one service that reads it.
	Owner int
	// Generate makes its value; nil means the value is the operator's, and the
	// file is created empty.
	Generate func() (string, error)
}

// RandomHex is n random bytes in hexadecimal.
func RandomHex(n int) func() (string, error) {
	return func() (string, error) {
		buffer := make([]byte, n)
		if _, err := rand.Read(buffer); err != nil {
			return "", err
		}
		return hex.EncodeToString(buffer), nil
	}
}

// RandomBase64 is n random bytes in standard base64.
func RandomBase64(n int) func() (string, error) {
	return func() (string, error) {
		buffer := make([]byte, n)
		if _, err := rand.Read(buffer); err != nil {
			return "", err
		}
		return base64.StdEncoding.EncodeToString(buffer), nil
	}
}

// Secrets are the control plane's secrets. A compose secret reaches its
// container with the host file's owner and mode, so each is owned by the one
// user id that reads it and is mode 0400; the directory above is root's, 0700.
var Secrets = []Secret{
	{Name: "postgres_password", Owner: PostgresUID, Generate: RandomHex(24)},
	// The API gateway's own read-only database role; the init step sets it.
	{Name: "api_gateway_database_password", Owner: ControlPlaneUID, Generate: RandomHex(24)},
	{Name: "session_key", Owner: ControlPlaneUID, Generate: RandomBase64(48)},
	{Name: "config_encryption_key", Owner: ControlPlaneUID, Generate: RandomBase64(32)},
	// The object storage is started with this key pair (RUSTFS_ACCESS_KEY_FILE and
	// RUSTFS_SECRET_KEY_FILE), and the control plane signs its requests with it.
	{Name: "object_storage_access_key", Owner: ControlPlaneUID, Generate: RandomHex(12)},
	{Name: "object_storage_secret_key", Owner: ControlPlaneUID, Generate: RandomHex(32)},
	// The node secret of Garage, the object storage of releases before RustFS:
	// a machine installed with one of them has it, and the update's
	// object-storage-copy step starts Garage with it once. A machine installed
	// since gets one it never uses, so the compose file's secret always exists.
	{Name: "object_storage_rpc_secret", Owner: ControlPlaneUID, Generate: RandomHex(32)},
	// The single sign-on client secret, the identity provider's: empty until the
	// operator writes it (the Single sign-on guide).
	{Name: "oidc_client_secret", Owner: ControlPlaneUID},
	// A provided control plane API key's digest, the provisioning system's: empty
	// until it writes one (the Secrets guide).
	{Name: "control_plane_api_key_digest", Owner: ControlPlaneUID},
}

// gatewayKey and gatewayKeyDigest are the API gateway's own control plane API
// key, with which it submits its error reports, and the digest the control plane
// checks: a pair, so a pair that lost one half is replaced whole (the control
// plane revokes the replaced key at its next start).
const (
	gatewayKey       = "api_gateway_outbound_control_plane_api_key"
	gatewayKeyDigest = "api_gateway_control_plane_api_key_digest"
)

// EnsureSecrets writes every secret this machine lacks, owned by its reader and
// mode 0400, and gives an existing secret whose owner is not its reader that
// owner (a release may run a service as another user than the one before; the
// update job holds CHOWN for it). With repair it also restores every existing
// secret's mode: the install on the machine does, so a repair fixes a file that
// lost it. An existing value is never replaced: a regenerated database password
// or encryption key would lose the database or the stored license key. It
// answers what it created.
func (m Machine) EnsureSecrets(layout Layout, repair bool) ([]string, error) {
	directory := layout.SecretsDirectory()
	if repair || !m.Exists(directory) {
		if err := m.Directory(directory, 0o700); err != nil {
			return nil, err
		}
	}
	var created []string
	for _, secret := range Secrets {
		path := filepath.Join(directory, secret.Name)
		info, err := os.Stat(m.path(path))
		missing := errors.Is(err, fs.ErrNotExist) || (err == nil && info.Size() == 0 && secret.Generate != nil)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return created, fmt.Errorf("could not read %s: %w", path, err)
		}
		if missing {
			value := ""
			if secret.Generate != nil {
				if value, err = secret.Generate(); err != nil {
					return created, fmt.Errorf("could not generate %s: %w", secret.Name, err)
				}
			}
			if err := m.WriteFile(path, []byte(value), 0o400); err != nil {
				return created, err
			}
			created = append(created, secret.Name)
		}
		if repair || missing || !m.ownedBy(path, secret.Owner) {
			if err := m.secure(path, secret.Owner); err != nil {
				return created, err
			}
		}
	}
	keyPath, digestPath := filepath.Join(directory, gatewayKey), filepath.Join(directory, gatewayKeyDigest)
	missingPair := !m.nonEmpty(keyPath) || !m.nonEmpty(digestPath)
	if missingPair {
		value, err := RandomHex(32)()
		if err != nil {
			return created, fmt.Errorf("could not generate the API gateway's control plane API key: %w", err)
		}
		key := "onprem-cp-" + value
		if err := m.WriteFile(digestPath, []byte(digest([]byte(key))), 0o400); err != nil {
			return created, err
		}
		if err := m.WriteFile(keyPath, []byte(key), 0o400); err != nil {
			return created, err
		}
		created = append(created, gatewayKey, gatewayKeyDigest)
	}
	if repair || missingPair {
		for _, path := range []string{keyPath, digestPath} {
			if err := m.secure(path, ControlPlaneUID); err != nil {
				return created, err
			}
		}
	}
	return created, nil
}

func (m Machine) secure(path string, owner int) error {
	if err := m.chown(path, owner); err != nil {
		return err
	}
	if err := os.Chmod(m.path(path), 0o400); err != nil {
		return fmt.Errorf("could not set the mode of %s: %w", path, err)
	}
	return nil
}

// ownedBy reports whether path's owner is uid; false when it cannot be read.
func (m Machine) ownedBy(path string, uid int) bool {
	if m.Owner != nil {
		owner, ok := m.Owner(m.path(path))
		return ok && owner == uid
	}
	info, err := os.Lstat(m.path(path))
	if err != nil {
		return false
	}
	owner, ok := ownerOf(info)
	return ok && owner == uid
}

func (m Machine) nonEmpty(path string) bool {
	info, err := os.Stat(m.path(path))
	return err == nil && info.Size() > 0
}

// EnsureSettings writes settings.env on the first install; an existing one is
// kept whole, because it names the database password. The services' settings of
// the config file become lines of it (ApplyToServices).
func (m Machine) EnsureSettings(layout Layout) (bool, error) {
	if m.nonEmpty(layout.SettingsFile()) {
		return false, nil
	}
	password, err := m.ReadFile(filepath.Join(layout.SecretsDirectory(), "postgres_password"))
	if err != nil {
		return false, fmt.Errorf("could not read the database password: %w", err)
	}
	content := fmt.Sprintf(`# The control plane's settings on this machine, written once by the installer
# and kept by every update. The database password is also in
# secrets/postgres_password; change both together, or neither. Only the
# control plane reads this file; the API gateway gets no owner credentials.
# This machine's identity is in machine.env.
DATABASE_URL=postgresql+asyncpg://onprem_ai:%s@postgres:5432/onprem_ai
`, strings.TrimSpace(string(password)))
	return true, m.WriteFile(layout.SettingsFile(), []byte(content), 0o600)
}

// EnsureMachineIdentity writes machine.env on the first install, with a new
// identity for this control-plane machine; an existing one is kept whole. A
// machine installed before machine.env existed has its identity in
// settings.env: that identity moves to machine.env, and settings.env loses the
// line, so the identity keeps one home and never changes.
func (m Machine) EnsureMachineIdentity(layout Layout) (bool, error) {
	if m.nonEmpty(layout.MachineIdentityFile()) {
		return false, nil
	}
	identity := ""
	var settings []byte
	if m.nonEmpty(layout.SettingsFile()) {
		existing, err := m.ReadEnvironment(layout.SettingsFile())
		if err != nil {
			return false, err
		}
		identity = existing["CONTROL_PLANE_NODE_ID"]
		if settings, err = m.ReadFile(layout.SettingsFile()); err != nil {
			return false, fmt.Errorf("could not read settings.env: %w", err)
		}
	}
	if identity == "" {
		generated, err := randomUUID()
		if err != nil {
			return false, err
		}
		identity = generated
	}
	content := fmt.Sprintf(`# This control-plane machine's identity, written once by the installer and
# kept by every update. The control plane, the edge certificate writer and the
# API gateway on this machine read it; inference nodes know this machine and
# its API gateway by it. It holds no secret. Never change it: inference nodes
# and the control plane's records name this machine by it.
CONTROL_PLANE_NODE_ID=%s
`, identity)
	if err := m.WriteFile(layout.MachineIdentityFile(), []byte(content), 0o644); err != nil {
		return false, err
	}
	if settings != nil {
		var kept []string
		for _, line := range strings.Split(string(settings), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "CONTROL_PLANE_NODE_ID=") {
				continue
			}
			kept = append(kept, line)
		}
		if err := m.WriteFile(layout.SettingsFile(), []byte(strings.Join(kept, "\n")), 0o600); err != nil {
			return false, err
		}
	}
	return true, nil
}

// randomUUID is a version 4 UUID.
func randomUUID() (string, error) {
	buffer := make([]byte, 16)
	if _, err := rand.Read(buffer); err != nil {
		return "", fmt.Errorf("could not generate an identity: %w", err)
	}
	buffer[6] = buffer[6]&0x0f | 0x40
	buffer[8] = buffer[8]&0x3f | 0x80
	text := hex.EncodeToString(buffer)
	return text[0:8] + "-" + text[8:12] + "-" + text[12:16] + "-" + text[16:20] + "-" + text[20:32], nil
}

// ReadEnvironment reads a KEY=value file into a map; a missing file is empty.
// A setting the file holds under an earlier name is answered under its name
// of today: the release before wrote the generated files an update starts from.
func (m Machine) ReadEnvironment(path string) (map[string]string, error) {
	content, err := m.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		// A machine installed before 5.7.0 that no command of this release
		// wrote to yet (its update ran with the program of the release
		// before) has its values in the legacy file only.
		legacy, isGenerated := legacyNames[filepath.Base(path)]
		if !isGenerated {
			return map[string]string{}, nil
		}
		if content, err = m.ReadFile(filepath.Join(filepath.Dir(path), legacy)); errors.Is(err, fs.ErrNotExist) {
			return map[string]string{}, nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("could not read %s: %w", path, err)
	}
	values := map[string]string{}
	scanner := bufio.NewScanner(bytes.NewReader(content))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if found {
			values[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), `"`)
		}
	}
	return withCurrentNames(values), scanner.Err()
}

// overrideNotice is the whole content of the compose.override.yaml the
// installer writes where none exists: a comment that points to the
// documentation, which stays the one place that says what goes where. A file
// with only comments changes nothing in the compose project.
const overrideNotice = `# Do not put settings in this file.
#
# Compose reads it on top of the release's compose.yaml at every install and
# update, so whatever is written here can break or silently undo a later
# release. The settings of this control plane are in
#     /etc/onprem-ai/control-plane/config.env
# Edit that file, then run: sudo onprem-ai-ctl config apply
# The guide "Files and folders on the machine", under Documentation in the
# control plane's menu, says which file is for what.
`

// EnsureOverrideNotice writes compose.override.yaml with only the notice above
// when the file does not exist, and leaves an existing one exactly as it is:
// it may hold an operator's additions. It answers whether it wrote the file.
func (m Machine) EnsureOverrideNotice(layout Layout) (bool, error) {
	if m.Exists(layout.OverrideFile()) {
		return false, nil
	}
	if err := m.WriteFile(layout.OverrideFile(), []byte(overrideNotice), 0o644); err != nil {
		return false, err
	}
	return true, nil
}

// ComposeEnvironment is the compose file's variables, .env: rewritten every run
// from the run's choices. The machine's own values are kept from the previous
// file: UPDATE_JOB_EXTRA_HOSTS (host entries the machine's compose override
// gives the services, which the update job needs too), the forward proxy
// (HTTPS_PROXY and NO_PROXY) and the two shared
// routers' addresses the edge believes the client's address from. A machine set
// up with v4.0.0 names the router in front of the API port EDGE_TRUSTED_ROUTER_ADDRESSES;
// its value is carried over under the current name.
type ComposeEnvironment struct {
	InstallDirectory string
	// DataDirectory is the folder the data belongs in (Layout.Home), which
	// container-admission-control hands to the update job. onprem-ai-ctl gives
	// compose the same value on every command (engine.Command.DataFolder); the
	// line is for the files of a release before.
	DataDirectory      string
	SoftwareReleaseURL string
	APIHTTPSPort       int
	AdminHTTPSPort     int
	// NodeConnectHTTPSPort is the port of inference nodes when it is not the
	// API port; 0 when they share it.
	NodeConnectHTTPSPort int
	// PreviousNodeConnectHTTPSPort is the port inference nodes connected to
	// before the last change, until every one of them has moved; 0 when none
	// has to move. PreviousNodeConnectPortListener is the listener that keeps
	// it open; 0 when the edge proxy's own service publishes the port still.
	PreviousNodeConnectHTTPSPort    int
	PreviousNodeConnectPortListener int
	// PreviousAdminHTTPSPort is the port the web UI had before a change made in
	// the web UI or through MCP, open until somebody has signed in on
	// AdminHTTPSPort (admin_port.go). 0 when there is none.
	PreviousAdminHTTPSPort int
	// APIHTTPPort is the API's plain HTTP port; 0 while plain HTTP is off.
	APIHTTPPort         int
	UpdateJobExtraHosts string
	APITrustedProxies   string
	AdminTrustedProxies string
	// HTTPSProxy and NoProxy are the forward proxy this machine's control
	// plane reaches the internet through, HTTPS_PROXY and NO_PROXY: the
	// config file's values, or on a machine without the file the ones kept
	// from the previous generated file.
	HTTPSProxy string
	NoProxy    string
	// HTTPProxy and AllProxy are the config file's HTTP_PROXY and ALL_PROXY,
	// passed on to the services in both cases.
	HTTPProxy string
	AllProxy  string
	// ContainerEngine is the engine the stack runs on, chosen at the first
	// install and kept by every later run.
	ContainerEngine ContainerEngine
	// TrustedCertificateAuthoritiesDirectory is the machine's
	// trusted-certificate-authorities folder, which the compose file mounts
	// into the containers that read it: the operating system's fixed path
	// (Layout.TrustedCertificateAuthoritiesDirectory), written by every run
	// and never kept from the previous file, because it is not a setting.
	TrustedCertificateAuthoritiesDirectory string
	// MachineTrustStoreDirectory and MachineTrustStoreFile are where the
	// machine's own trust store is (MachineTrustStore): the folder the compose
	// file mounts into the bundle writer and the bundle's name in it, or the
	// empty folder and no name on a machine with none. Written by every run on
	// the machine, never kept from the previous file.
	MachineTrustStoreDirectory string
	MachineTrustStoreFile      string
}

// TrustedCertificateAuthoritiesDirectoryVariable is the .env variable that
// names the machine's trusted-certificate-authorities folder to the compose
// file.
const TrustedCertificateAuthoritiesDirectoryVariable = "TRUSTED_CERTIFICATE_AUTHORITIES_DIRECTORY"

// The compose file's variables for the port inference nodes connected to before
// a change (node_port.go). They are the platform's own, never a setting.
const (
	previousNodeConnectHTTPSPortVariable    = "PREVIOUS_NODE_CONNECT_HTTPS_PORT"
	previousNodeConnectPortListenerVariable = "PREVIOUS_NODE_CONNECT_PORT_LISTENER"
)

// Render is the .env content.
func (e ComposeEnvironment) Render() []byte {
	content := fmt.Appendf(nil, `CONTROL_PLANE_INSTALL_DIRECTORY=%s
CONTROL_PLANE_DATA_DIRECTORY=%s
SOFTWARE_RELEASE_URL=%s
UPDATE_JOB_EXTRA_HOSTS=%s
API_TRUSTED_PROXY_ADDRESSES=%s
ADMIN_TRUSTED_PROXY_ADDRESSES=%s
API_HTTPS_PORT=%d
ADMIN_HTTPS_PORT=%d
CONTAINER_ENGINE=%s
CONTAINER_ENGINE_SOCKET=%s
CONTAINER_LOG_MAX_SIZE=%s
`, e.InstallDirectory, e.DataDirectory, e.SoftwareReleaseURL, e.UpdateJobExtraHosts, e.APITrustedProxies,
		e.AdminTrustedProxies, e.APIHTTPSPort, e.AdminHTTPSPort, e.engineName(), e.ContainerEngine.HostSocket(),
		e.ContainerEngine.LogMaxSize())
	for _, port := range []struct {
		variable string
		number   int
	}{
		{"NODE_CONNECT_HTTPS_PORT", e.NodeConnectHTTPSPort},
		{previousNodeConnectHTTPSPortVariable, e.PreviousNodeConnectHTTPSPort},
		{previousNodeConnectPortListenerVariable, e.PreviousNodeConnectPortListener},
		{"API_HTTP_PORT", e.APIHTTPPort},
		{previousAdminHTTPSPortVariable, e.PreviousAdminHTTPSPort},
	} {
		// Written only when set: a service of the compose file runs when its
		// variable has a value.
		if port.number != 0 {
			content = fmt.Appendf(content, "%s=%d\n", port.variable, port.number)
		}
	}
	if e.TrustedCertificateAuthoritiesDirectory != "" {
		content = fmt.Appendf(content, "%s=%s\n", TrustedCertificateAuthoritiesDirectoryVariable, e.TrustedCertificateAuthoritiesDirectory)
	}
	if e.MachineTrustStoreDirectory != "" {
		content = fmt.Appendf(content, "%s=%s\n%s=%s\n", MachineTrustStoreDirectoryVariable, e.MachineTrustStoreDirectory,
			MachineTrustStoreFileVariable, e.MachineTrustStoreFile)
	}
	// The proxy settings are written only when set: an empty value removes
	// the setting, and an empty line would hand every container an empty
	// variable instead of none.
	if e.HTTPSProxy != "" {
		content = fmt.Appendf(content, "HTTPS_PROXY=%s\n", e.HTTPSProxy)
	}
	if e.NoProxy != "" {
		content = fmt.Appendf(content, "NO_PROXY=%s\n", e.NoProxy)
	}
	if e.HTTPProxy != "" {
		content = fmt.Appendf(content, "HTTP_PROXY=%s\n", e.HTTPProxy)
	}
	if e.AllProxy != "" {
		content = fmt.Appendf(content, "ALL_PROXY=%s\n", e.AllProxy)
	}
	return fmt.Appendf(content, `# The same settings under their earlier names: an update that is taken back
# runs the release before on this file.
DISTRIBUTION_BASE_URL=%s
TRUSTED_PROXY_ADDRESSES_INFERENCE_PORT=%s
TRUSTED_PROXY_ADDRESSES_CONTROL_PLANE_PORT=%s
INFERENCE_PORT=%d
CONTROL_PLANE_PORT=%d
`, e.SoftwareReleaseURL, e.APITrustedProxies, e.AdminTrustedProxies, e.APIHTTPSPort, e.AdminHTTPSPort)
}

func (e ComposeEnvironment) engineName() string {
	if e.ContainerEngine.Name == "" {
		return EngineDocker
	}
	return e.ContainerEngine.Name
}

// KeepMachineValues carries the machine's own values over from the previous .env.
func (e *ComposeEnvironment) KeepMachineValues(previous map[string]string) {
	e.NodeConnectHTTPSPort = portOr(previous["NODE_CONNECT_HTTPS_PORT"], 0)
	e.PreviousNodeConnectHTTPSPort = portOr(previous[previousNodeConnectHTTPSPortVariable], 0)
	e.PreviousNodeConnectPortListener = portOr(previous[previousNodeConnectPortListenerVariable], 0)
	e.APIHTTPPort = portOr(previous["API_HTTP_PORT"], 0)
	e.PreviousAdminHTTPSPort = portOr(previous[previousAdminHTTPSPortVariable], 0)
	e.UpdateJobExtraHosts = previous["UPDATE_JOB_EXTRA_HOSTS"]
	e.APITrustedProxies = previous["API_TRUSTED_PROXY_ADDRESSES"]
	if e.APITrustedProxies == "" {
		e.APITrustedProxies = previous["EDGE_TRUSTED_ROUTER_ADDRESSES"]
	}
	e.AdminTrustedProxies = previous["ADMIN_TRUSTED_PROXY_ADDRESSES"]
	e.HTTPSProxy = previous["HTTPS_PROXY"]
	e.NoProxy = previous["NO_PROXY"]
	e.HTTPProxy = previous["HTTP_PROXY"]
	e.AllProxy = previous["ALL_PROXY"]
}

// InstalledRelease is the release recorded as installed here, or the zero
// record when none is.
func InstalledRelease(machine Machine, layout Layout) (ReleaseRecord, error) {
	content, err := machine.ReadFile(layout.ReleaseFile())
	if errors.Is(err, fs.ErrNotExist) {
		return ReleaseRecord{}, nil
	}
	if err != nil {
		return ReleaseRecord{}, fmt.Errorf("could not read the installed release %s: %w", layout.ReleaseFile(), err)
	}
	var record ReleaseRecord
	if err := json.Unmarshal(content, &record); err != nil {
		return ReleaseRecord{}, Unexpected("release-record-unreadable", fmt.Sprintf(
			"The record of the installed release, %s, cannot be read (%v). Nothing was changed. Report this message.", layout.ReleaseFile(), err))
	}
	return record, nil
}

// ReleaseRecord is the installed release, which the control plane reads.
type ReleaseRecord struct {
	Release        string `json:"release"`
	ManifestSHA256 string `json:"manifest_sha256"`
	// ProgramTarget is the machine's build target (linux-amd64, darwin-arm64),
	// recorded by the install on the machine: the update job runs in a Linux
	// container, also on macOS, and places the program built for the machine.
	ProgramTarget string `json:"program_target,omitempty"`
	// OnDemandImages are the release's images no compose service runs
	// (ManifestImage.OnDemand), from its verified manifest: the control plane
	// reads here which image to start for one, by digest.
	OnDemandImages []OnDemandImage `json:"on_demand_images,omitempty"`
}

// OnDemandImage is one on-demand image of the installed release.
type OnDemandImage struct {
	Component string `json:"component"`
	Reference string `json:"reference"`
	Digest    string `json:"digest"`
}

// KeepPreviousRelease keeps the installed pair (compose file and record) as the
// previous one. Nothing is kept on a machine without a release.
func (m Machine) KeepPreviousRelease(layout Layout) error {
	current, err := m.ReadFile(layout.ComposeFile())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not read the running compose file: %w", err)
	}
	if err := m.WriteFile(layout.PreviousComposeFile(), current, 0o644); err != nil {
		return err
	}
	if record, err := m.ReadFile(layout.ReleaseFile()); err == nil {
		return m.WriteFile(layout.PreviousReleaseFile(), record, 0o644)
	}
	return nil
}

// SwitchRelease makes release the installed one. The current pair (compose
// file and record) is first kept as the previous pair, then the new compose
// file and the new record are renamed into place, each written durably
// (WriteFile). A power loss between the steps leaves one of: the old pair; the
// new compose file with the old record. Which release runs is decided by the
// compose file's content, never by the record alone: RecoverInterruptedUpdate
// compares compose.yaml with the digest the update recorded when it began to
// switch, and goes back to the previous pair.
func (m Machine) SwitchRelease(layout Layout, composeFile []byte, record ReleaseRecord) error {
	content, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	if err := m.KeepPreviousRelease(layout); err != nil {
		return err
	}
	if err := m.WriteFile(layout.ComposeFile(), composeFile, 0o644); err != nil {
		return err
	}
	if err := m.WriteFile(layout.ReleaseFile(), append(content, '\n'), 0o644); err != nil {
		return err
	}
	if err := removeIfPresent(m.path(layout.NextComposeFile())); err != nil {
		return fmt.Errorf("could not remove %s: %w", layout.NextComposeFile(), err)
	}
	return nil
}

// ReturnToPreviousRelease puts the previous pair back: the record and the
// compose file of the release before the last switch. The compose file goes last:
// it says which release runs, so a stop before it goes back once more.
func (m Machine) ReturnToPreviousRelease(layout Layout) error {
	previous, err := m.ReadFile(layout.PreviousComposeFile())
	if err != nil {
		return fmt.Errorf("could not read the previous release's compose file: %w", err)
	}
	// The switch writes this file first: when it is the previous one still (a full
	// disk), nothing was switched, and going back must not need to write either.
	if current, err := m.ReadFile(layout.ComposeFile()); err == nil && bytes.Equal(current, previous) {
		return nil
	}
	record, err := m.ReadFile(layout.PreviousReleaseFile())
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// A machine switched before the previous record was kept: the record
		// of the release that failed is removed, so nothing names it as
		// running; the control plane reports its package's version until the
		// next install or update records one.
		if err := removeIfPresent(m.path(layout.ReleaseFile())); err != nil {
			return fmt.Errorf("could not remove the failed release's record: %w", err)
		}
	case err != nil:
		return fmt.Errorf("could not read the previous release's record: %w", err)
	default:
		if err := m.WriteFile(layout.ReleaseFile(), record, 0o644); err != nil {
			return err
		}
	}
	return m.WriteFile(layout.ComposeFile(), previous, 0o644)
}

// PrepareInstalledReleaseDirectory creates the installed release's directory
// before the stack starts (Podman refuses a bind mount whose source does not
// exist), and moves a record a machine keeps at the old path into it.
func (m Machine) PrepareInstalledReleaseDirectory(layout Layout) error {
	if err := m.Directory(layout.InstalledReleaseDirectory(), 0o755); err != nil {
		return err
	}
	if m.Exists(layout.ReleaseFile()) || !m.Exists(layout.LegacyReleaseFile()) {
		return nil
	}
	if err := os.Rename(m.path(layout.LegacyReleaseFile()), m.path(layout.ReleaseFile())); err != nil {
		return fmt.Errorf("could not move the installed release's record to %s: %w", layout.ReleaseFile(), err)
	}
	return nil
}

// legacyNames are the names releases before 5.7.0 gave the generated files.
var legacyNames = map[string]string{
	"config.generated.env":           ".env",
	"backend.generated.env":          "settings.env",
	"machine-identity.generated.env": "machine.env",
}

// legacyPairs are the generated files with the names releases before 5.7.0
// gave them.
func legacyPairs(layout Layout) [][2]string {
	return [][2]string{
		{layout.EnvironmentFile(), layout.LegacyEnvironmentFile()},
		{layout.SettingsFile(), layout.LegacySettingsFile()},
		{layout.MachineIdentityFile(), layout.LegacyMachineIdentityFile()},
	}
}

// AdoptLegacyFiles gives a machine installed before 5.7.0 its generated files:
// each legacy file whose generated file does not exist yet is copied to the
// generated name, with its mode. The legacy files stay, because the previous
// release's compose file names them. It answers the files it created.
func (m Machine) AdoptLegacyFiles(layout Layout) ([]string, error) {
	var adopted []string
	for _, pair := range legacyPairs(layout) {
		generated, legacy := pair[0], pair[1]
		if m.Exists(generated) || !m.Exists(legacy) || m.isPlaceholder(legacy) {
			continue
		}
		content, err := m.ReadFile(legacy)
		if err != nil {
			return adopted, fmt.Errorf("could not read %s to adopt it as %s: %w", legacy, generated, err)
		}
		mode := fs.FileMode(0o600)
		if information, err := os.Stat(m.path(legacy)); err == nil {
			mode = information.Mode().Perm()
		}
		if err := m.WriteFile(generated, content, mode); err != nil {
			return adopted, fmt.Errorf("could not write %s from %s: %w", generated, legacy, err)
		}
		adopted = append(adopted, generated)
	}
	return adopted, nil
}

// SyncLegacyFiles writes each generated file's content into its legacy file,
// for every legacy file that exists, so that going back to the previous
// release (whose compose file names the legacy files) runs with the values in
// effect. A machine installed with 5.7.0 or later has no legacy file and
// nothing is written.
func (m Machine) SyncLegacyFiles(layout Layout) error {
	for _, pair := range legacyPairs(layout) {
		generated, legacy := pair[0], pair[1]
		if !m.Exists(legacy) || !m.Exists(generated) || m.isPlaceholder(legacy) {
			continue
		}
		content, err := m.ReadFile(generated)
		if err != nil {
			return fmt.Errorf("could not read %s to keep %s for the previous release: %w", generated, legacy, err)
		}
		previous, err := m.ReadFile(legacy)
		if err == nil && string(previous) == string(content) {
			continue
		}
		mode := fs.FileMode(0o600)
		if information, err := os.Stat(m.path(generated)); err == nil {
			mode = information.Mode().Perm()
		}
		if err := m.WriteFile(legacy, content, mode); err != nil {
			return fmt.Errorf("could not keep %s for the previous release: %w", legacy, err)
		}
	}
	return nil
}

// environmentPlaceholder is the .env of a control plane installed with 5.7.0
// or later: compose reads a project folder's .env by itself, so the file says
// where the settings are instead of holding them.
const environmentPlaceholder = `# Not read by the control plane. Do not edit this file.
# The settings of this control plane are in
#     /etc/onprem-ai/control-plane/config.env
# Edit that file, then run: sudo onprem-ai-ctl config apply
# onprem-ai-ctl generates config.generated.env in this folder from it and
# passes it to docker compose with --env-file.
`

// isPlaceholder says whether the file at path holds only comments.
func (m Machine) isPlaceholder(path string) bool {
	content, err := m.ReadFile(path)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(content)) {
		if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			return false
		}
	}
	return true
}

// EnsureEnvironmentPlaceholder writes the .env placeholder when the install
// folder has no .env (a machine installed with 5.7.0 or later). A machine
// installed before keeps its .env, which the previous release reads.
func (m Machine) EnsureEnvironmentPlaceholder(layout Layout) (bool, error) {
	if m.Exists(layout.LegacyEnvironmentFile()) {
		return false, nil
	}
	return true, m.WriteFile(layout.LegacyEnvironmentFile(), []byte(environmentPlaceholder), 0o644)
}

// RemoveLegacyFiles removes the files releases before 5.7.0 read from the
// install directory, once a release that keeps its data in the data folder
// runs: settings.env and machine.env go, and a .env with values becomes the
// placeholder. It answers what it removed.
func (m Machine) RemoveLegacyFiles(layout Layout) ([]string, error) {
	var removed []string
	for _, path := range []string{layout.LegacySettingsFile(), layout.LegacyMachineIdentityFile()} {
		if !m.Exists(path) {
			continue
		}
		if err := os.Remove(m.path(path)); err != nil {
			return removed, err
		}
		removed = append(removed, filepath.Base(path))
	}
	if m.Exists(layout.LegacyEnvironmentFile()) && !m.isPlaceholder(layout.LegacyEnvironmentFile()) {
		if err := m.WriteFile(layout.LegacyEnvironmentFile(), []byte(environmentPlaceholder), 0o644); err != nil {
			return removed, err
		}
		removed = append(removed, ".env (now a notice)")
	}
	return removed, nil
}
