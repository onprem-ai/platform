package productionusage

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// modulePath is the module's import path; internal packages are addressed
// as modulePath + "/" + their module-root-relative directory.
const modulePath = "github.com/onprem-ai/platform/planes/inference/lifecycle-manager"

// TestProductionUsageAudit is the internal-API usage gate: it fails the
// module when an exported symbol under internal/** has zero production
// (non-test) callers outside its own package — the "built but never
// wired" class (the tunnel's Reconcile, VerifyDockerContainers) that the
// `unused` linter cannot see, because both of those hid behind their own
// packages' _test.go files, which is exactly the usage this audit refuses
// to count.
//
// Counting rules:
//
//   - A production caller is a reference in a non-test .go file outside the
//     defining package's directory. cmd/** counts — the CLI is a production
//     caller. The tests/ tree (the fake control plane binary, the e2e
//     harness, fixtures) does NOT count: it is development tooling, so
//     machinery reachable only from there still surfaces as a finding.
//   - Package-level symbols (funcs, types, consts, vars) are matched
//     precisely outside the defining package: a selector `pkgident.Symbol`
//     where pkgident resolves to the defining package through the file's
//     import block (aliases and dot imports handled). Inside the defining
//     package a bare identifier counts, with declaration positions —
//     function, method, type, const, var, field, parameter, receiver,
//     import, and label names, selector members, struct-literal keys, :=
//     and range targets — subtracted, so a symbol referenced only by its
//     own declaration is NOT used.
//   - Methods on exported types (declared methods and interface methods)
//     are matched by NAME: any selector `.Symbol` counts, in the defining
//     package or out.
//
// Every finding has zero external production callers, and the audit splits
// findings into two classes with different required actions:
//
//   - UNWIRED — no production reference anywhere, not even the defining
//     package's own non-test code. This is the class the gate exists for;
//     both live instances (Reconcile, VerifyDockerContainers) were unwired
//     symbols whose only users were tests. Each unwired finding needs a
//     per-symbol entry in productionUsageExceptions (deliberate: fixture,
//     test seam, future-phase seam, vocabulary mirror, registered gap) or
//     the gate fails.
//   - IN-PACKAGE ONLY — the defining package's production code references
//     the symbol, so the machinery runs; the export is over-exposed, not
//     unwired. These are acknowledged per package in
//     inPackageOnlyPackageExceptions (the exceptions file names the
//     register entry that tracks the unexport-or-accept decision), and an
//     unacknowledged package fails the gate.
//
// The exceptions file is validated in both directions so the ledger cannot
// rot: a symbol entry naming a symbol that no longer exists, or that has
// gained an external production caller, fails; a package blanket covering
// nothing fails.
//
// Approximation limits — the tool is a net, not a proof:
//
//   - Method name-matching overcounts: `.Close(` on an unrelated type
//     marks every package's Close method as used (false negatives), and a
//     same-named struct field access can mask an unused method inside the
//     defining package. The converse still holds strongly: a method whose
//     name appears in no selector outside its own package's tests is a
//     high-confidence finding.
//   - Methods invoked only through reflection or by code outside this
//     module (fmt's String, error's Error, JSON marshalers, gRPC and
//     net/http handler interfaces) read as unwired (false positives).
//     Those belong in the exceptions file with a reason naming the caller.
//   - Struct fields and embedded fields are not enumerated; a symbol
//     referenced only through a field name is invisible (false negatives).
//   - Methods on unexported types are not enumerated (they cannot be named
//     outside the package).
//   - A type named only in its own methods' receiver lists reads as
//     in-package wired; a local variable shadowing a package identifier,
//     or an assignment to a same-named package-level var, can mask or
//     invent a same-package use.
//   - Files with build constraints for other platforms are scanned
//     regardless of the current GOOS, in both directions: a darwin-only
//     caller counts, and a darwin-only definition is audited.
//   - Direct callers only: a symbol whose sole consumer is itself a
//     package with no production caller still counts as wired. The net
//     catches zero-reference symbols, not dead subgraphs.
//
// Every unwired finding belongs in exactly one bucket, per the register:
// wired (fix this tool's approximation, not the code), deliberate
// exception (exceptions.go, with a one-line reason), or a gap (a register
// entry in docs/proposals/flagged-gaps.md, cross-referenced from the exception
// that keeps the gate green until it lands).
//
// Setting PRODUCTION_USAGE_DUMP=<path> writes the full findings table
// (symbol, kind, class, own-package test users) as a tab-separated file
// for triage; the gate result is unaffected.
func TestProductionUsageAudit(t *testing.T) {
	root := moduleRoot(t)
	sources := parseModule(t, root)
	symbols := enumerateExportedSymbols(sources)
	byKey := make(map[string]exportedSymbol, len(symbols))
	for _, s := range symbols {
		byKey[s.key] = s
	}

	type finding struct {
		symbol    exportedSymbol
		testUsers []string
		unwired   bool // no production reference anywhere, own package included
	}
	var findings []finding
	for _, s := range symbols {
		used, testUsers, wiredInOwnPackage := false, []string{}, false
		for _, sf := range sources {
			if sf.dir == s.dir {
				if ref, ok := referenceIn(s, sf); ok {
					if sf.isTest {
						testUsers = append(testUsers, ref)
					} else {
						wiredInOwnPackage = true
					}
				}
				continue
			}
			if !sf.isTest {
				if _, ok := referenceIn(s, sf); ok {
					used = true
					break
				}
			}
		}
		if used {
			continue
		}
		sort.Strings(testUsers)
		findings = append(findings, finding{symbol: s, testUsers: testUsers, unwired: !wiredInOwnPackage})
	}
	slices.SortFunc(findings, func(left, right finding) int { return cmp.Compare(left.symbol.key, right.symbol.key) })

	// Split by class and by which exceptions file covers each.
	var unlistedUnwired, unlistedInPackage []finding
	inPackageByPkg := map[string][]finding{}
	exceptedUnwired, exceptedInPackage := 0, 0
	for _, f := range findings {
		if f.unwired {
			if _, deliberate := productionUsageExceptions[f.symbol.key]; deliberate {
				exceptedUnwired++
			} else {
				unlistedUnwired = append(unlistedUnwired, f)
			}
			continue
		}
		inPackageByPkg[f.symbol.dir] = append(inPackageByPkg[f.symbol.dir], f)
		if _, acknowledged := inPackageOnlyPackageExceptions[f.symbol.dir]; acknowledged {
			exceptedInPackage++
		} else {
			unlistedInPackage = append(unlistedInPackage, f)
		}
	}

	// The ledger must stay true: entries for symbols that vanished or
	// gained a production caller, and blankets that cover nothing, fail.
	for key := range productionUsageExceptions {
		s, ok := byKey[key]
		if !ok {
			t.Errorf("production-usage audit: stale exception %q; no exported symbol matches this key (removed, renamed, or a typo in the exceptions file)", key)
			continue
		}
		for _, sf := range sources {
			if sf.isTest || sf.dir == s.dir {
				continue
			}
			if ref, ok := referenceIn(s, sf); ok {
				t.Errorf("production-usage audit: stale exception %q; it now has a production caller outside its package (%s); remove the exception", key, ref)
				break
			}
		}
	}
	for dir := range inPackageOnlyPackageExceptions {
		if len(inPackageByPkg[dir]) == 0 {
			t.Errorf("production-usage audit: stale package blanket %q; it covers no in-package-only finding (its symbols gained external callers, were unexported, or moved class); remove the blanket", dir)
		}
	}

	if dump := os.Getenv("PRODUCTION_USAGE_DUMP"); dump != "" {
		var b strings.Builder
		for _, f := range findings {
			class := "in-package-only"
			if f.unwired {
				class = "unwired"
			}
			fmt.Fprintf(&b, "%s\t%s\t%s\t%s\n", f.symbol.key, f.symbol.kind, class, strings.Join(f.testUsers, " "))
		}
		if err := os.WriteFile(dump, []byte(b.String()), 0o644); err != nil {
			t.Fatalf("production-usage audit: dumping to %s: %v", dump, err)
		}
	}

	for _, f := range unlistedUnwired {
		users := strings.Join(f.testUsers, ", ")
		if users == "" {
			users = "none; not even its own package's tests use it"
		} else {
			users = "own-package test users (these do NOT count): " + users
		}
		t.Errorf(`production-usage audit; UNWIRED: %s (%s, defined %s:%d)
    zero production (non-test) callers anywhere, not even its own package's code
    %s
    deliberate → add %q: "<one-line reason>" to productionUsageExceptions in internal/productionusage/exceptions.go
    a gap → register it in docs/proposals/flagged-gaps.md and except it here with the register cross-reference
    actually wired → the audit may have missed the reference; the approximation limits are documented on TestProductionUsageAudit`,
			f.symbol.key, f.symbol.kind, f.symbol.defFile, f.symbol.defLine, users, f.symbol.key)
	}
	for _, f := range unlistedInPackage {
		t.Errorf(`production-usage audit; IN-PACKAGE ONLY: %s (%s, defined %s:%d)
    its own package's production code runs it, but no other package references the export
    over-exported → unexport it, or acknowledge the package's whole in-package-only surface by adding %q: "<reason>" to inPackageOnlyPackageExceptions in internal/productionusage/exceptions.go`,
			f.symbol.key, f.symbol.kind, f.symbol.defFile, f.symbol.defLine, f.symbol.dir)
	}
	if n := len(unlistedUnwired) + len(unlistedInPackage); n > 0 {
		t.Errorf("production-usage audit: %d unlisted finding(s) (%d unwired, %d in-package-only across %d package(s)); %d finding(s) are already listed as deliberate exceptions",
			n, len(unlistedUnwired), len(unlistedInPackage), len(inPackageByPkg), exceptedUnwired+exceptedInPackage)
	} else {
		t.Logf("production-usage audit: clean; %d unwired and %d in-package-only finding(s), all listed in internal/productionusage/exceptions.go (%d symbol entries, %d package blankets)",
			exceptedUnwired, exceptedInPackage, len(productionUsageExceptions), len(inPackageOnlyPackageExceptions))
	}
}

// moduleRoot walks up from the working directory to the directory holding
// go.mod, so the audit scans the module it gates no matter which package
// the test runs from.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(".")
	if err != nil {
		t.Fatalf("production-usage audit: working directory: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("production-usage audit: no go.mod found above the working directory")
		}
		dir = parent
	}
}

type importSpec struct {
	alias string // "" = the package's own name, "." = dot import, "_" = blank import
	path  string
}

// sourceFile is one parsed .go file reduced to what the audit needs: its
// identity, its imports, indexes of the references its code makes, and
// (for internal non-test files) the AST for symbol enumeration.
type sourceFile struct {
	rel        string // module-root-relative path, forward slashes
	dir        string // module-root-relative directory of the file
	pkg        string // package clause name
	isTest     bool
	imports    []importSpec
	qualified  map[string]map[string]int // pkg ident → selector name → first line
	selAll     map[string]int            // every selector name → first line
	identTotal map[string]int            // every identifier occurrence, by name
	identDecl  map[string]int            // identifier occurrences in declaration/name positions
	fset       *token.FileSet            // positions for ast, when kept
	ast        *ast.File                 // kept for internal non-test files only
}

// usesIdent reports whether sf uses the identifier name in an expression
// (as opposed to declaring it). Declaration positions — function, method,
// type, const, var, field, parameter, receiver, import, and label names,
// selector members, struct-literal keys, := and range targets — are
// subtracted from the raw count, so a symbol referenced only by its own
// declaration does not count as used.
func (sf *sourceFile) usesIdent(name string) bool {
	return sf.identTotal[name] > sf.identDecl[name]
}

// exportedSymbol is one exported declaration under internal/**.
type exportedSymbol struct {
	key      string // "internal/pkg.Name" or "internal/pkg.Type.Method"
	kind     string // func, type, const, var, method, interface-method
	dir      string // defining directory, module-root-relative
	pkg      string // defining package's clause name
	name     string
	typeName string // receiver/interface type for methods
	isMethod bool
	defFile  string
	defLine  int
}

// parseModule parses every .go file of the module (tests/ excluded as
// development tooling) and returns per-file reference indexes, keeping the
// ASTs of internal non-test files for symbol enumeration. Files are parsed
// exactly once; the whole scan is a source read, not a type-check.
func parseModule(t *testing.T, root string) []*sourceFile {
	t.Helper()
	var rels []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch {
			case d.Name() == ".git" || d.Name() == "vendor" || d.Name() == "testdata":
				return fs.SkipDir
			case d.Name() == "tests" && filepath.Dir(p) == root:
				return fs.SkipDir // the fake-control-plane and e2e tree: tooling, not production
			}
			return nil
		}
		if strings.HasSuffix(p, ".go") {
			rels = append(rels, filepath.ToSlash(strings.TrimPrefix(p, root+string(filepath.Separator))))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("production-usage audit: walking %s: %v", root, err)
	}
	sort.Strings(rels)

	fset := token.NewFileSet()
	sources := make([]*sourceFile, 0, len(rels))
	for _, rel := range rels {
		// Mode 0: full parse, no comments — everything the audit reads
		// (imports, decls, selector expressions) comes from the AST.
		af, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(rel)), nil, 0)
		if err != nil {
			t.Fatalf("production-usage audit: parsing %s: %v", rel, err)
		}
		sf := &sourceFile{
			rel:        rel,
			dir:        path.Dir(rel),
			pkg:        af.Name.Name,
			isTest:     strings.HasSuffix(rel, "_test.go"),
			qualified:  map[string]map[string]int{},
			selAll:     map[string]int{},
			identTotal: map[string]int{},
			identDecl:  map[string]int{},
			fset:       fset,
		}
		for _, im := range af.Imports {
			ip, err := strconv.Unquote(im.Path.Value)
			if err != nil {
				t.Fatalf("production-usage audit: import path in %s: %v", rel, err)
			}
			alias := ""
			if im.Name != nil {
				alias = im.Name.Name
			}
			sf.imports = append(sf.imports, importSpec{alias: alias, path: ip})
		}
		ast.Inspect(af, func(n ast.Node) bool {
			if sel, ok := n.(*ast.SelectorExpr); ok {
				line := fset.Position(sel.Sel.Pos()).Line
				if id, ok := sel.X.(*ast.Ident); ok {
					if sf.qualified[id.Name] == nil {
						sf.qualified[id.Name] = map[string]int{}
					}
					if _, seen := sf.qualified[id.Name][sel.Sel.Name]; !seen {
						sf.qualified[id.Name][sel.Sel.Name] = line
					}
				}
				if _, seen := sf.selAll[sel.Sel.Name]; !seen {
					sf.selAll[sel.Sel.Name] = line
				}
			}
			if id, ok := n.(*ast.Ident); ok {
				sf.identTotal[id.Name]++
			}
			// Declaration and member-name positions are not uses.
			switch e := n.(type) {
			case *ast.FuncDecl: // function and method names
				sf.identDecl[e.Name.Name]++
			case *ast.TypeSpec: // type names
				sf.identDecl[e.Name.Name]++
			case *ast.ValueSpec: // const and var names
				for _, nm := range e.Names {
					sf.identDecl[nm.Name]++
				}
			case *ast.ImportSpec: // import aliases
				if e.Name != nil {
					sf.identDecl[e.Name.Name]++
				}
			case *ast.LabeledStmt: // labels
				sf.identDecl[e.Label.Name]++
			case *ast.SelectorExpr: // the member name itself
				sf.identDecl[e.Sel.Name]++
			case *ast.Field: // parameters, receivers, results, struct and interface members
				for _, nm := range e.Names {
					sf.identDecl[nm.Name]++
				}
			case *ast.KeyValueExpr: // struct-literal keys are field names
				if id, ok := e.Key.(*ast.Ident); ok {
					sf.identDecl[id.Name]++
				}
			case *ast.RangeStmt: // range variables are declarations
				if id, ok := e.Key.(*ast.Ident); ok && id.Name != "_" {
					sf.identDecl[id.Name]++
				}
				if id, ok := e.Value.(*ast.Ident); ok && id.Name != "_" {
					sf.identDecl[id.Name]++
				}
			case *ast.AssignStmt: // := declares its left-hand identifiers
				if e.Tok == token.DEFINE {
					for _, lhs := range e.Lhs {
						if id, ok := lhs.(*ast.Ident); ok {
							sf.identDecl[id.Name]++
						}
					}
				}
			}
			return true
		})
		if !sf.isTest && strings.HasPrefix(sf.dir, "internal/") {
			sf.ast = af // kept for enumerateExportedSymbols
		}
		sources = append(sources, sf)
	}
	return sources
}

// enumerateExportedSymbols inventories the exported declarations of every
// package under internal/** from its non-test files: package-level funcs,
// types, consts, and vars; methods on exported types; and methods of
// exported interfaces.
func enumerateExportedSymbols(sources []*sourceFile) []exportedSymbol {
	var symbols []exportedSymbol
	add := func(sf *sourceFile, name, typeName, kind string, line int) {
		qualified := name
		isMethod := typeName != ""
		if isMethod {
			qualified = typeName + "." + name
		}
		symbols = append(symbols, exportedSymbol{
			key: sf.dir + "." + qualified, kind: kind, dir: sf.dir, pkg: sf.pkg,
			name: name, typeName: typeName, isMethod: isMethod, defFile: sf.rel, defLine: line,
		})
	}
	for _, sf := range sources {
		if sf.ast == nil {
			continue
		}
		for _, decl := range sf.ast.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !token.IsExported(d.Name.Name) {
					continue
				}
				if d.Recv == nil || len(d.Recv.List) == 0 {
					add(sf, d.Name.Name, "", "func", sf.fset.Position(d.Name.Pos()).Line)
					continue
				}
				if base := receiverBaseTypeName(d.Recv.List[0].Type); token.IsExported(base) {
					add(sf, d.Name.Name, base, "method", sf.fset.Position(d.Name.Pos()).Line)
				}
			case *ast.GenDecl:
				switch d.Tok {
				case token.TYPE:
					for _, spec := range d.Specs {
						ts, ok := spec.(*ast.TypeSpec)
						if !ok || !token.IsExported(ts.Name.Name) {
							continue
						}
						add(sf, ts.Name.Name, "", "type", sf.fset.Position(ts.Name.Pos()).Line)
						if it, ok := ts.Type.(*ast.InterfaceType); ok {
							for _, field := range it.Methods.List {
								for _, n := range field.Names {
									if token.IsExported(n.Name) {
										add(sf, n.Name, ts.Name.Name, "interface-method", sf.fset.Position(n.Pos()).Line)
									}
								}
							}
						}
					}
				case token.CONST, token.VAR:
					for _, spec := range d.Specs {
						vs, ok := spec.(*ast.ValueSpec)
						if !ok {
							continue
						}
						for _, n := range vs.Names {
							if token.IsExported(n.Name) {
								add(sf, n.Name, "", d.Tok.String(), sf.fset.Position(n.Pos()).Line)
							}
						}
					}
				}
			}
		}
	}
	slices.SortFunc(symbols, func(left, right exportedSymbol) int { return cmp.Compare(left.key, right.key) })
	return symbols
}

// receiverBaseTypeName unwraps a method receiver expression (pointer,
// generic instantiation, parens) to the base type name that owns the
// method.
func receiverBaseTypeName(recv ast.Expr) string {
	for {
		switch e := recv.(type) {
		case *ast.StarExpr:
			recv = e.X
		case *ast.IndexExpr:
			recv = e.X
		case *ast.IndexListExpr:
			recv = e.X
		case *ast.ParenExpr:
			recv = e.X
		case *ast.Ident:
			return e.Name
		default:
			return ""
		}
	}
}

// referenceIn reports whether sf references symbol s, and where. The
// caller decides what counts: this matcher only looks at how the reference
// is spelled. Same-package files reference package-level symbols as bare
// identifiers; other files must resolve a qualifier to the defining
// package through their imports. Methods match by selector name anywhere.
func referenceIn(s exportedSymbol, sf *sourceFile) (string, bool) {
	if s.isMethod {
		if line, ok := sf.selAll[s.name]; ok {
			return fmt.Sprintf("%s:%d", sf.rel, line), true
		}
		return "", false
	}
	if sf.dir == s.dir && sf.pkg == s.pkg {
		if sf.usesIdent(s.name) {
			return fmt.Sprintf("%s (same package)", sf.rel), true
		}
		return "", false
	}
	importPath := modulePath + "/" + s.dir
	for _, im := range sf.imports {
		if im.path != importPath {
			continue
		}
		switch im.alias {
		case "_":
			continue
		case ".":
			if sf.usesIdent(s.name) {
				return sf.rel + " (dot import)", true
			}
		default:
			ident := im.alias
			if ident == "" {
				ident = s.pkg
			}
			if line, ok := sf.qualified[ident][s.name]; ok {
				return fmt.Sprintf("%s:%d", sf.rel, line), true
			}
		}
	}
	return "", false
}
