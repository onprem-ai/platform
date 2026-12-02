package deploymentplans

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	platformv1 "github.com/onprem-ai/platform/contracts/gen/go/onprem_ai/platform/v1"
)

// envFileSecretValue is an env file value no refusal, error or rendering may
// ever contain.
const envFileSecretValue = "___probe___-secret-value-7f3a"

var envFileBytes = []byte("API_KEY=" + envFileSecretValue + "\n")

func pinnedEnvFileMessage(name string, content []byte) *platformv1.PinnedEnvFile {
	return &platformv1.PinnedEnvFile{
		EnvFileId:             "___probe___-env-file-" + name,
		EnvFileVersionNumber:  3,
		EnvFileNameAsRendered: name,
		EnvFileBytes:          content,
		EnvFileSha256:         sha256Hex(content),
	}
}

func pinnedEnvFile(name string, content []byte) PinnedEnvFile {
	return PinnedEnvFile{
		EnvFileID:             "___probe___-env-file-" + name,
		EnvFileVersionNumber:  3,
		EnvFileNameAsRendered: name,
		EnvFileBytes:          content,
		EnvFileSHA256:         sha256Hex(content),
	}
}

func TestAReferenceCarriesItsPinnedEnvFilesInOrder(t *testing.T) {
	message := referenceOf(planFiles)
	message.PinnedEnvFiles = []*platformv1.PinnedEnvFile{
		pinnedEnvFileMessage("shared.env", []byte("A=1\n")),
		pinnedEnvFileMessage("engine-secrets.env", envFileBytes),
	}
	reference, err := ReferenceFromProtobuf(message)
	if err != nil {
		t.Fatal(err)
	}
	if len(reference.PinnedEnvFiles) != 2 || reference.PinnedEnvFiles[0].EnvFileNameAsRendered != "shared.env" ||
		reference.PinnedEnvFiles[1].EnvFileNameAsRendered != "engine-secrets.env" {
		t.Fatalf("PinnedEnvFiles = %v", reference.PinnedEnvFiles)
	}
	for _, verb := range []string{"%v", "%+v", "%#v", "%s"} {
		if rendered := fmt.Sprintf(verb, reference); strings.Contains(rendered, envFileSecretValue) {
			t.Fatalf("%s of the reference shows an env file's bytes: %s", verb, rendered)
		}
	}
}

func TestAPinnedEnvFileOfTheWrongShapeIsRefused(t *testing.T) {
	cases := map[string]struct {
		mutate func([]*platformv1.PinnedEnvFile) []*platformv1.PinnedEnvFile
		want   string
	}{
		"a path": {
			func(pinned []*platformv1.PinnedEnvFile) []*platformv1.PinnedEnvFile {
				pinned[0].EnvFileNameAsRendered = "../shared.env"
				return pinned
			},
			`"../shared.env", which is not one filename`,
		},
		"a duplicate": {
			func(pinned []*platformv1.PinnedEnvFile) []*platformv1.PinnedEnvFile {
				return append(pinned, pinnedEnvFileMessage("shared.env", nil))
			},
			`"shared.env" twice`,
		},
		"a SHA-256 that is not hex": {
			func(pinned []*platformv1.PinnedEnvFile) []*platformv1.PinnedEnvFile {
				pinned[0].EnvFileSha256 = "not-a-hash"
				return pinned
			},
			`"not-a-hash", which is not a lowercase hex SHA-256`,
		},
		"a dot directory": {
			func(pinned []*platformv1.PinnedEnvFile) []*platformv1.PinnedEnvFile {
				pinned[0].EnvFileNameAsRendered = ".."
				return pinned
			},
			`"..", which is not one filename`,
		},
		"a relative container path": {
			func(pinned []*platformv1.PinnedEnvFile) []*platformv1.PinnedEnvFile {
				pinned[0].ContainerPath = "run/token"
				return pinned
			},
			`at "run/token", which is not an absolute path`,
		},
		"a container path with a parent segment": {
			func(pinned []*platformv1.PinnedEnvFile) []*platformv1.PinnedEnvFile {
				pinned[0].ContainerPath = "/run/../etc/passwd"
				return pinned
			},
			"is not an absolute path of plain segments",
		},
		"two env files mounted at one path": {
			func(pinned []*platformv1.PinnedEnvFile) []*platformv1.PinnedEnvFile {
				pinned[0].ContainerPath = "/run/token"
				second := pinnedEnvFileMessage("other.txt", nil)
				second.ContainerPath = "/run/token"
				return append(pinned, second)
			},
			`both at "/run/token"`,
		},
		"a deleted version with bytes": {
			func(pinned []*platformv1.PinnedEnvFile) []*platformv1.PinnedEnvFile {
				pinned[0].EnvFileVersionDeleted = true
				return pinned
			},
			"as deleted and also carries its bytes",
		},
	}
	for name, testCase := range cases {
		t.Run(name, func(t *testing.T) {
			message := referenceOf(planFiles)
			message.PinnedEnvFiles = testCase.mutate(
				[]*platformv1.PinnedEnvFile{pinnedEnvFileMessage("shared.env", envFileBytes)})
			_, err := ReferenceFromProtobuf(message)
			if err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("error = %v, want it to contain %q", err, testCase.want)
			}
			if strings.Contains(err.Error(), envFileSecretValue) {
				t.Fatalf("the refusal shows an env file's bytes: %v", err)
			}
		})
	}
}

func TestBytesThatDoNotMatchTheirSHA256AreRefusedNamingBothHashes(t *testing.T) {
	pinned := pinnedEnvFile("engine-secrets.env", envFileBytes)
	pinned.EnvFileBytes = []byte("API_KEY=tampered-" + envFileSecretValue + "\n")
	err := VerifyPinnedEnvFiles([]PinnedEnvFile{pinnedEnvFile("shared.env", nil), pinned})
	var mismatch *EnvFileSHA256MismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("error = %v, want an *EnvFileSHA256MismatchError", err)
	}
	for _, want := range []string{"engine-secrets.env", sha256Hex(envFileBytes), sha256Hex(pinned.EnvFileBytes)} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not name %q", err, want)
		}
	}
	if strings.Contains(err.Error(), envFileSecretValue) {
		t.Fatalf("the refusal shows an env file's bytes: %v", err)
	}
}

func TestADeletedVersionIsRefusedNamingItsSHA256(t *testing.T) {
	pinned := pinnedEnvFile("shared.env", envFileBytes)
	pinned.EnvFileBytes, pinned.EnvFileVersionDeleted = nil, true
	err := VerifyPinnedEnvFiles([]PinnedEnvFile{pinned})
	var deleted *EnvFileVersionDeletedError
	if !errors.As(err, &deleted) || !strings.Contains(err.Error(), sha256Hex(envFileBytes)) ||
		!strings.Contains(err.Error(), "was deleted") {
		t.Fatalf("error = %v", err)
	}
}

func TestAReplicasEnvFilesAreWrittenReadableByTheNodeOnly(t *testing.T) {
	store := NewStore(t.TempDir())
	first := []PinnedEnvFile{pinnedEnvFile("shared.env", []byte("A=1\n")), pinnedEnvFile("old.env", envFileBytes)}
	if err := store.WriteEnvFiles("replica-a", first); err != nil {
		t.Fatal(err)
	}
	second := []PinnedEnvFile{pinnedEnvFile("shared.env", []byte("A=2\n"))}
	if err := store.WriteEnvFiles("replica-a", second); err != nil {
		t.Fatal(err)
	}
	directory := store.EnvFilesDirectory("replica-a")
	info, err := os.Stat(directory)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("directory = %v, %v; want mode 0700", info, err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != 1 || entries[0].Name() != "shared.env" {
		t.Fatalf("entries = %v, %v; the unpinned old.env must be gone", entries, err)
	}
	fileInfo, err := os.Stat(filepath.Join(directory, "shared.env"))
	if err != nil || fileInfo.Mode().Perm() != 0o600 {
		t.Fatalf("shared.env = %v, %v; want mode 0600", fileInfo, err)
	}
	if written, _ := os.ReadFile(filepath.Join(directory, "shared.env")); string(written) != "A=2\n" {
		t.Fatalf("shared.env = %q", written)
	}
	if digests, err := store.HeldDigests(); err != nil || len(digests) != 0 {
		t.Fatalf("HeldDigests() = %v, %v; the env files directory is not a plan", digests, err)
	}

	if err := store.RemoveEnvFiles("replica-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(directory); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the removed replica's env files remain: %v", err)
	}
	if err := store.RemoveEnvFiles("replica-never"); err != nil {
		t.Fatalf("RemoveEnvFiles of a replica without env files = %v", err)
	}
}

func TestBytesThatDoNotMatchTheirSHA256NeverReachTheDisk(t *testing.T) {
	store := NewStore(t.TempDir())
	pinned := pinnedEnvFile("shared.env", envFileBytes)
	pinned.EnvFileBytes = []byte("tampered")
	var mismatch *EnvFileSHA256MismatchError
	if err := store.WriteEnvFiles("replica-a", []PinnedEnvFile{pinned}); !errors.As(err, &mismatch) {
		t.Fatalf("error = %v", err)
	}
	if _, err := os.Stat(store.EnvFilesDirectory("replica-a")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("an env files directory was written: %v", err)
	}
}

func TestAReplicaIDThatIsNotADirectoryNameIsRefused(t *testing.T) {
	store := NewStore(t.TempDir())
	if err := store.WriteEnvFiles("../escape", nil); err == nil ||
		!strings.Contains(err.Error(), "is not usable as a directory name") {
		t.Fatalf("error = %v", err)
	}
}

func TestAFormat4PlanPinsOnlyNameDotEnvAndNoMount(t *testing.T) {
	for name, pinned := range map[string]*platformv1.PinnedEnvFile{
		"another extension": pinnedEnvFileMessage("engine.conf", envFileBytes),
		"a mounted env file": func() *platformv1.PinnedEnvFile {
			message := pinnedEnvFileMessage("token.env", envFileBytes)
			message.ContainerPath = "/run/token"
			return message
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			message := referenceOf(planFiles)
			message.DeploymentPlanFormatVersion = baseFormatVersion
			message.PinnedEnvFiles = []*platformv1.PinnedEnvFile{pinned}
			if _, err := ReferenceFromProtobuf(message); err == nil ||
				!strings.Contains(err.Error(), "format 4") {
				t.Fatalf("error = %v, want a refusal naming format 4", err)
			}
		})
	}
	message := referenceOf(planFiles)
	message.DeploymentPlanFormatVersion = baseFormatVersion
	message.PinnedEnvFiles = []*platformv1.PinnedEnvFile{pinnedEnvFileMessage("shared.env", envFileBytes)}
	if _, err := ReferenceFromProtobuf(message); err != nil {
		t.Fatalf("a format 4 plan with <name>.env = %v, want it accepted", err)
	}
}

func TestAFormat5PlanPinsAnyFilenameAndAMountedEnvFile(t *testing.T) {
	mounted := pinnedEnvFileMessage("hf-token.txt", []byte("not KEY=value text\n"))
	mounted.ContainerPath = "/run/secrets/hf-token.txt"
	message := referenceOf(planFiles)
	message.PinnedEnvFiles = []*platformv1.PinnedEnvFile{pinnedEnvFileMessage("Engine.Settings.conf", envFileBytes), mounted}
	reference, err := ReferenceFromProtobuf(message)
	if err != nil {
		t.Fatal(err)
	}
	if reference.PinnedEnvFiles[0].Mounted() || !reference.PinnedEnvFiles[1].Mounted() ||
		reference.PinnedEnvFiles[1].ContainerPath != "/run/secrets/hf-token.txt" {
		t.Fatalf("PinnedEnvFiles = %v", reference.PinnedEnvFiles)
	}
}

func TestAMountedEnvFileIsWrittenReadableForTheContainerInsideTheNodeOnlyDirectory(t *testing.T) {
	store := NewStore(t.TempDir())
	mounted := pinnedEnvFile("hf-token.txt", []byte("token\n"))
	mounted.ContainerPath = "/run/secrets/hf-token.txt"
	if err := store.WriteEnvFiles("replica-a", []PinnedEnvFile{pinnedEnvFile("shared.env", []byte("A=1\n")), mounted}); err != nil {
		t.Fatal(err)
	}
	directory := store.EnvFilesDirectory("replica-a")
	for name, want := range map[string]os.FileMode{"shared.env": 0o600, "hf-token.txt": 0o644} {
		info, err := os.Stat(filepath.Join(directory, name))
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("%s = %v, %v; want mode %o", name, info, err, want)
		}
	}
	if info, err := os.Stat(directory); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("directory = %v, %v; want mode 0700", info, err)
	}
}
