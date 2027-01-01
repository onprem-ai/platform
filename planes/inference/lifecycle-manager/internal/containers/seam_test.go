package containers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// dockerFieldNames are the Docker Engine API's own JSON field names the node
// reads or writes. Outside this package none of them may appear as a
// string-literal map key: a package that indexes a map with one reads
// Docker's JSON, and a map literal keyed with one builds Docker's request
// JSON. Both belong to the adapter.
var dockerFieldNames = []string{
	"Actor", "ApiVersion", "AttachStderr", "AttachStdout", "Attributes", "Binds",
	"CDISpecDirs", "Capabilities", "CgroupPermissions", "Cmd", "Config",
	"CpuShares", "DeviceIDs", "DeviceRequests", "Devices", "DockerRootDir",
	"Driver", "DriverStatus", "EndpointsConfig", "Entrypoint", "Env", "ExitCode",
	"ExposedPorts", "FinishedAt", "HostConfig", "HostIp", "HostPort", "Id",
	"Image", "Labels", "LogConfig", "Memory", "MemoryReservation", "Mounts",
	"NanoCpus", "NetworkMode", "NetworkSettings", "NetworkingConfig", "Names",
	"OOMKilled", "OperatingSystem", "PathInContainer", "PathOnHost", "Pid",
	"PortBindings", "Ports", "RepoDigests", "RestartCount", "RestartPolicy",
	"Runtime", "Runtimes", "SecurityOpt", "SecurityOptions", "ShmSize", "StartedAt", "State",
	"Ulimits",
}

// TestNoPackageOutsideTheAdapterReadsDockerFields keeps Docker's words in
// the Docker adapter: every non-test Go file of the module outside this
// package is parsed, and a string-literal map key that is one of Docker's
// field names, read through an index expression or written in a map
// literal, fails the test with its place. The values these packages need
// are the runtime-neutral ones of observations.go.
func TestNoPackageOutsideTheAdapterReadsDockerFields(t *testing.T) {
	root := moduleRootDirectory(t)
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
		fileSet := token.NewFileSet()
		file, err := parser.ParseFile(fileSet, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		relative, _ := filepath.Rel(root, path)
		ast.Inspect(file, func(node ast.Node) bool {
			switch typed := node.(type) {
			case *ast.IndexExpr:
				if name, ok := dockerFieldKey(typed.Index); ok {
					findings = append(findings, relative+":"+strconv.Itoa(fileSet.Position(typed.Pos()).Line)+
						": reads Docker's field "+strconv.Quote(name)+" from a map")
				}
			case *ast.CompositeLit:
				if _, isMap := typed.Type.(*ast.MapType); !isMap {
					return true
				}
				for _, element := range typed.Elts {
					pair, isPair := element.(*ast.KeyValueExpr)
					if !isPair {
						continue
					}
					if name, ok := dockerFieldKey(pair.Key); ok {
						findings = append(findings, relative+":"+strconv.Itoa(fileSet.Position(pair.Pos()).Line)+
							": builds Docker's field "+strconv.Quote(name)+" in a map literal")
					}
				}
			}
			return true
		})
		return nil
	})
	if walkErr != nil {
		t.Fatalf("could not parse the module's Go files: %v", walkErr)
	}
	if len(findings) > 0 {
		t.Fatalf("these packages read or build the Docker Engine API's own JSON outside the Docker adapter "+
			"(internal/containers); read the runtime-neutral values of internal/containers/observations.go "+
			"instead, or add the decoding to the adapter:\n  %s", strings.Join(findings, "\n  "))
	}
}

// TestTheExportedSurfaceCarriesNoRawJSON keeps map[string]any inside the
// Docker adapter: no exported function, method, interface method or struct
// field of this package takes or answers a map[string]any (or a slice or
// map of them), so no caller can receive Docker's JSON from the client.
func TestTheExportedSurfaceCarriesNoRawJSON(t *testing.T) {
	fileSet := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var findings []string
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fileSet, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		report := func(position token.Pos, what string) {
			findings = append(findings, name+":"+strconv.Itoa(fileSet.Position(position).Line)+": "+what)
		}
		for _, declaration := range file.Decls {
			switch typed := declaration.(type) {
			case *ast.FuncDecl:
				if !typed.Name.IsExported() || !exportedReceiver(typed) {
					continue
				}
				if carriesRawJSON(typed.Type) {
					report(typed.Pos(), typed.Name.Name+" takes or answers map[string]any")
				}
			case *ast.GenDecl:
				for _, specification := range typed.Specs {
					typeSpec, isType := specification.(*ast.TypeSpec)
					if !isType || !typeSpec.Name.IsExported() {
						continue
					}
					switch shape := typeSpec.Type.(type) {
					case *ast.StructType:
						for _, field := range shape.Fields.List {
							if exportedField(field) && carriesRawJSON(field.Type) {
								report(field.Pos(), typeSpec.Name.Name+" has an exported field of map[string]any")
							}
						}
					case *ast.InterfaceType:
						for _, method := range shape.Methods.List {
							if carriesRawJSON(method.Type) {
								report(method.Pos(), typeSpec.Name.Name+"'s method takes or answers map[string]any")
							}
						}
					default:
						if carriesRawJSON(shape) {
							report(typeSpec.Pos(), typeSpec.Name.Name+" is map[string]any")
						}
					}
				}
			}
		}
	}
	if len(findings) > 0 {
		t.Fatalf("the containers package hands Docker's raw JSON to its callers; answer a runtime-neutral "+
			"value (observations.go) and keep map[string]any inside the adapter:\n  %s", strings.Join(findings, "\n  "))
	}
}

// dockerFieldKey is a string-literal key that names one of Docker's fields.
func dockerFieldKey(expression ast.Expr) (string, bool) {
	literal, isLiteral := expression.(*ast.BasicLit)
	if !isLiteral || literal.Kind != token.STRING {
		return "", false
	}
	value, err := strconv.Unquote(literal.Value)
	if err != nil {
		return "", false
	}
	return value, slices.Contains(dockerFieldNames, value)
}

// carriesRawJSON says whether a type expression holds a map[string]any
// anywhere: as itself, as an element, or in a function's parameters or
// results.
func carriesRawJSON(expression ast.Expr) bool {
	found := false
	ast.Inspect(expression, func(node ast.Node) bool {
		mapType, isMap := node.(*ast.MapType)
		if !isMap {
			return true
		}
		key, keyIsIdent := mapType.Key.(*ast.Ident)
		value := mapType.Value
		if keyIsIdent && key.Name == "string" && isAnyType(value) {
			found = true
		}
		return !found
	})
	return found
}

func isAnyType(expression ast.Expr) bool {
	if ident, isIdent := expression.(*ast.Ident); isIdent {
		return ident.Name == "any"
	}
	if iface, isInterface := expression.(*ast.InterfaceType); isInterface {
		return len(iface.Methods.List) == 0
	}
	return false
}

// exportedReceiver says whether a function is package-level or a method of
// an exported type: a method of an unexported type is not reachable by name.
func exportedReceiver(function *ast.FuncDecl) bool {
	if function.Recv == nil || len(function.Recv.List) == 0 {
		return true
	}
	receiver := function.Recv.List[0].Type
	if star, isStar := receiver.(*ast.StarExpr); isStar {
		receiver = star.X
	}
	if index, isIndex := receiver.(*ast.IndexExpr); isIndex {
		receiver = index.X
	}
	ident, isIdent := receiver.(*ast.Ident)
	return isIdent && ident.IsExported()
}

func exportedField(field *ast.Field) bool {
	if len(field.Names) == 0 {
		return true
	}
	for _, name := range field.Names {
		if name.IsExported() {
			return true
		}
	}
	return false
}

// moduleRootDirectory is the lifecycle manager module's root: the nearest
// directory above this package holding a go.mod.
func moduleRootDirectory(t *testing.T) string {
	t.Helper()
	directory, err := filepath.Abs(".")
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(directory, "go.mod")); err == nil {
			return directory
		}
		parent := filepath.Dir(directory)
		if parent == directory {
			t.Fatal("no go.mod above the containers package")
		}
		directory = parent
	}
}
