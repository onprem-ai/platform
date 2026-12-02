package engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// engineFlags are the engine command line's own flags: a string literal that
// is one of them, or starts with one followed by "=", builds an engine command
// line, which belongs to the adapter (docs/architecture/container-engine-seam.md,
// rule 2). Plain words that are also engine subcommands ("up", "ps", "logs")
// are not refused alone: they are common English, and every engine command
// line we build carries one of these flags or the program's name.
var engineFlags = []string{
	"--project-name", "--project-directory", "--file", "--wait", "--wait-timeout", "--remove-orphans",
	"--no-deps", "--detach", "--pull", "--rmi", "--volumes", "--format", "--filter", "--rm", "--no-recreate",
}

// engineFlagsAlone are refused only as an exact literal: "-T" is compose
// exec's flag and means nothing else in this module.
var engineFlagsAlone = []string{"-T"}

// enginePrograms are the engine's programs: a literal that is exactly one of
// them starts or names the engine's command line.
var enginePrograms = []string{"docker", "podman"}

// engineTemplates are refused wherever they stand: a Go template the engine's
// command line reads, and the variables that point it at a socket or a
// configuration.
var engineTemplates = []string{"{{.", "DOCKER_HOST", "DOCKER_CONFIG"}

// engineWordFiles are the files outside the adapter that may name an engine
// program as a word, never as a command: the path in the module, the literals
// allowed there, and why. Keep it small: a new entry needs a reason that is
// not a command line. Engine flags and templates stay refused there too.
var engineWordFiles = map[string]struct {
	literals []string
	reason   string
}{
	"internal/controlplane/engine.go": {
		literals: []string{"docker", "podman"},
		reason:   "the engine names .env records (CONTAINER_ENGINE=docker|podman), and the podman command's presence for a first install's choice",
	},
	"internal/controlplane/addresses.go": {
		literals: []string{"docker", "podman"},
		reason:   "prefixes of the network interface names the engines create, left out of the machine's addresses",
	},
	"internal/controlplane/unit.go": {
		literals: []string{"--wait"},
		reason:   "systemd-run's --wait, which waits for the transient unit that writes the keeper's units",
	},
	"internal/controlplane/firewall.go": {
		literals: []string{"podman"},
		reason:   "the name of the network interfaces Podman creates, whose firewalld zone is not the machine's own",
	},
}

// TestNoEngineCommandLineOutsideTheAdapter parses every non-test Go file of the
// module outside this package and fails on every finding of findViolations,
// naming the file and line.
func TestNoEngineCommandLineOutsideTheAdapter(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	var findings []string
	walkErr := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path == adapter || entry.Name() == "testdata" || (strings.HasPrefix(entry.Name(), ".") && path != root) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		findings = append(findings, findViolations(fileSet, file, filepath.ToSlash(relative))...)
		return nil
	})
	if walkErr != nil {
		t.Fatal(walkErr)
	}
	if len(findings) > 0 {
		t.Fatalf("engine words outside internal/engine, the one adapter (docs/architecture/container-engine-seam.md):\n%s",
			strings.Join(findings, "\n"))
	}
}

// findViolations answers every place in file that builds or names the engine's
// command line: a string literal that is an engine program's name (unless
// engineWordFiles allows it in this file), an engine flag (alone or with
// "=value"), a Go template, or DOCKER_HOST / DOCKER_CONFIG. Every literal is
// checked wherever it stands, so a constant holding "docker" is found at its
// declaration, and exec.Command(name), exec.LookPath or syscall.Exec with it
// cannot get through. relative is the file's path in the module.
func findViolations(fileSet *token.FileSet, file *ast.File, relative string) []string {
	var findings []string
	allowed := engineWordFiles[relative].literals
	ast.Inspect(file, func(node ast.Node) bool {
		literal, ok := node.(*ast.BasicLit)
		if !ok {
			return true
		}
		text, ok := stringLiteral(literal)
		if !ok {
			return true
		}
		at := relative + ":" + strconv.Itoa(fileSet.Position(literal.Pos()).Line)
		switch {
		case slices.Contains(enginePrograms, text) && !slices.Contains(allowed, text):
			findings = append(findings, at+": names the engine's program "+strconv.Quote(text))
		case isEngineFlag(text) && !slices.Contains(allowed, text):
			findings = append(findings, at+": names the engine flag "+strconv.Quote(text))
		}
		for _, word := range engineTemplates {
			if strings.Contains(text, word) {
				findings = append(findings, at+": names the engine's "+strconv.Quote(word))
			}
		}
		return true
	})
	return findings
}

func isEngineFlag(text string) bool {
	if slices.Contains(engineFlagsAlone, text) {
		return true
	}
	name, _, _ := strings.Cut(text, "=")
	return slices.Contains(engineFlags, name)
}

func stringLiteral(node ast.Node) (string, bool) {
	literal, ok := node.(*ast.BasicLit)
	if !ok || literal.Kind != token.STRING {
		return "", false
	}
	text, err := strconv.Unquote(literal.Value)
	return text, err == nil
}

// TestTheSeamTestSeesAViolation keeps the test above honest: it runs the same
// findViolations on sources that each build an engine command line in another
// way, and on sources that do not.
func TestTheSeamTestSeesAViolation(t *testing.T) {
	violations := map[string]string{
		"a direct command":      `exec.Command("docker", "compose", "ps")`,
		"a constant":            "const program = \"docker\"\n\nfunc g() { _ = exec.Command(program) }",
		"a look-up":             `exec.LookPath("podman")`,
		"a process replaced":    `syscall.Exec("/usr/bin/docker", []string{"docker", "ps"}, nil)`,
		"a flag with its value": `[]string{"--project-name=onprem-ai-control-plane"}`,
		"a compose file":        `[]string{"--file", "compose.yaml"}`,
		"an exec without tty":   `[]string{"exec", "-T", "backend"}`,
		"a removed run":         `[]string{"run", "--rm", "init"}`,
		"a template":            `"{{.State}}"`,
		"the socket variable":   `"DOCKER_HOST=unix:///run/podman/podman.sock"`,
		"the config variable":   `"DOCKER_CONFIG=/root/.docker"`,
		"a word not allowed":    "var prefixes = []string{\"podman\"}",
	}
	for name, code := range violations {
		if findings := violationsIn(t, code, "internal/controlplane/x.go"); len(findings) == 0 {
			t.Errorf("%s was not found: %s", name, code)
		}
	}
	clean := `[]string{"up", "logs", "--zone=public", "--permanent", "-f", "dockerfile", "the Docker daemon", "podman.socket", "docker0"}`
	if findings := violationsIn(t, clean, "internal/controlplane/x.go"); len(findings) != 0 {
		t.Errorf("plain words were refused: %v", findings)
	}
	if findings := violationsIn(t, `[]string{"docker", "podman"}`, "internal/controlplane/addresses.go"); len(findings) != 0 {
		t.Errorf("an allowed word was refused: %v", findings)
	}
	if findings := violationsIn(t, `[]string{"--project-name"}`, "internal/controlplane/addresses.go"); len(findings) == 0 {
		t.Error("an allowed file may name the engine's programs as words, never its flags")
	}
}

func violationsIn(t *testing.T, code, relative string) []string {
	t.Helper()
	source := "package x\n\nfunc f() { _ = " + code + " }\n"
	if strings.Contains(code, "\n") || strings.HasPrefix(code, "var ") {
		source = "package x\n\n" + code + "\n"
	}
	fileSet := token.NewFileSet()
	file, err := parser.ParseFile(fileSet, "x.go", source, 0)
	if err != nil {
		t.Fatalf("%s: %v", code, err)
	}
	return findViolations(fileSet, file, relative)
}
