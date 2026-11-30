package provisioner

import (
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"frameworks/cli/internal/releases"
)

// goDeclaration is one package-level function, method, type or variable, or one
// const block (its members can depend on each other through iota).
type goDeclaration struct {
	directory string
	name      string
	nodes     []ast.Node
	// imports maps the names the declaring file imports to repo directories.
	imports map[string]string
	// process holds the file's names for packages that can change the process
	// environment.
	process  map[string]bool
	variable bool
}

type goPackage struct {
	name    string
	imports []string
	embeds  []string
	// named holds the declarations a package-level name stands for. A type
	// stands for all its methods too, so calls through an interface or
	// reflection are followed without knowing the concrete call.
	named map[string][]*goDeclaration
	// startup holds init functions and the variable initializers that make a
	// call. They run whenever the package is linked, whether or not anything
	// calls it. An initializer that makes no call only stores a value: a
	// function it stores runs when something calls the variable.
	startup []*goDeclaration
}

// goCallGraph follows references between package-level declarations by name.
// It never resolves types or scopes: a local name that matches a package-level
// one counts as a reference, so it can reach too much but not too little.
type goCallGraph struct {
	root     string
	modules  map[string]string
	packages map[string]*goPackage
}

func (g *goCallGraph) repoDirectory(importPath string) string {
	for module, directory := range g.modules {
		if importPath == module || strings.HasPrefix(importPath, module+"/") {
			return directory + strings.TrimPrefix(importPath, module)
		}
	}
	return ""
}

func (g *goCallGraph) load(directory string) (*goPackage, error) {
	if loaded := g.packages[directory]; loaded != nil {
		return loaded, nil
	}
	context := build.Default
	context.GOOS, context.GOARCH, context.CgoEnabled = "linux", "amd64", true
	found, err := context.ImportDir(filepath.Join(g.root, directory), 0)
	if err != nil {
		return nil, fmt.Errorf("read package %s: %w", directory, err)
	}
	if len(found.CgoFiles)+len(found.SFiles) > 0 {
		return nil, fmt.Errorf("package %s uses cgo or assembly, which this test can't follow", directory)
	}
	loaded := &goPackage{name: found.Name, embeds: found.EmbedPatterns, named: map[string][]*goDeclaration{}}
	g.packages[directory] = loaded
	for _, importPath := range found.Imports {
		if imported := g.repoDirectory(importPath); imported != "" {
			if _, loadErr := g.load(imported); loadErr != nil {
				return nil, loadErr
			}
			loaded.imports = append(loaded.imports, imported)
		}
	}
	for _, name := range found.GoFiles {
		file, parseErr := parser.ParseFile(token.NewFileSet(), filepath.Join(g.root, directory, name), nil, parser.ParseComments)
		if parseErr != nil {
			return nil, parseErr
		}
		if err := g.index(loaded, directory, file); err != nil {
			return nil, fmt.Errorf("%s/%s: %w", directory, name, err)
		}
	}
	return loaded, nil
}

func (g *goCallGraph) index(loaded *goPackage, directory string, file *ast.File) error {
	for _, group := range file.Comments {
		for _, comment := range group.List {
			if strings.HasPrefix(comment.Text, "//go:linkname") {
				return fmt.Errorf("go:linkname can't be followed")
			}
		}
	}
	imports, process := map[string]string{}, map[string]bool{}
	for _, spec := range file.Imports {
		importPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			return err
		}
		if spec.Name != nil && spec.Name.Name == "." {
			return fmt.Errorf("the dot import of %s can't be followed", importPath)
		}
		imported := g.repoDirectory(importPath)
		name := path.Base(importPath)
		if imported != "" {
			name = g.packages[imported].name
		}
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if imported != "" {
			imports[name] = imported
		}
		switch importPath {
		case "os", "syscall", "golang.org/x/sys/unix":
			process[name] = true
		}
	}
	declare := func(name string, variable bool, nodes ...ast.Node) *goDeclaration {
		return &goDeclaration{directory: directory, name: name, nodes: nodes, imports: imports, process: process, variable: variable}
	}
	add := func(name string, declaration *goDeclaration) {
		if name == "_" {
			return // Nothing can refer to it.
		}
		loaded.named[name] = append(loaded.named[name], declaration)
	}
	for _, node := range file.Decls {
		switch node := node.(type) {
		case *ast.FuncDecl:
			nodes := []ast.Node{node.Type}
			if node.Recv != nil {
				nodes = append(nodes, node.Recv)
			}
			if node.Body != nil {
				nodes = append(nodes, node.Body)
			}
			declaration := declare(node.Name.Name, false, nodes...)
			switch {
			case node.Recv != nil:
				add(receiverTypeName(node.Recv.List[0].Type), declaration)
			case node.Name.Name == "init":
				loaded.startup = append(loaded.startup, declaration)
			default:
				add(node.Name.Name, declaration)
			}
		case *ast.GenDecl:
			block := declare("const block", false, node)
			for _, spec := range node.Specs {
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					add(spec.Name.Name, declare(spec.Name.Name, false, spec))
				case *ast.ValueSpec:
					declaration := block
					if node.Tok == token.VAR {
						declaration = declare(spec.Names[0].Name, true, spec)
						if makesCall(spec.Values) {
							loaded.startup = append(loaded.startup, declaration)
						}
					}
					for _, name := range spec.Names {
						add(name.Name, declaration)
					}
				}
			}
		}
	}
	return nil
}

// makesCall reports whether evaluating the expressions calls anything. A
// function literal's body doesn't run unless the literal is called, and that
// call is outside it. Every call expression counts, conversions included, so
// nothing has to be told apart.
func makesCall(expressions []ast.Expr) bool {
	found := false
	for _, expression := range expressions {
		ast.Inspect(expression, func(node ast.Node) bool {
			switch node.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				found = true
			}
			return true
		})
	}
	return found
}

func receiverTypeName(expression ast.Expr) string {
	switch expression := expression.(type) {
	case *ast.StarExpr:
		return receiverTypeName(expression.X)
	case *ast.ParenExpr:
		return receiverTypeName(expression.X)
	case *ast.IndexExpr:
		return receiverTypeName(expression.X)
	case *ast.IndexListExpr:
		return receiverTypeName(expression.X)
	case *ast.Ident:
		return expression.Name
	}
	return ""
}

// follow adds everything the declarations refer to, directly or indirectly.
func (g *goCallGraph) follow(reached map[*goDeclaration]bool, declarations ...*goDeclaration) {
	queue := declarations
	for len(queue) > 0 {
		declaration := queue[0]
		queue = queue[1:]
		if reached[declaration] {
			continue
		}
		reached[declaration] = true
		var visit func(ast.Node) bool
		visit = func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.SelectorExpr:
				if name, ok := node.X.(*ast.Ident); ok {
					if imported := g.packages[declaration.imports[name.Name]]; imported != nil {
						queue = append(queue, imported.named[node.Sel.Name]...)
					}
				}
				ast.Inspect(node.X, visit)
				return false
			case *ast.Field:
				ast.Inspect(node.Type, visit)
				return false
			case *ast.Ident:
				queue = append(queue, g.packages[declaration.directory].named[node.Name]...)
			}
			return true
		}
		for _, node := range declaration.nodes {
			ast.Inspect(node, visit)
		}
	}
}

// reachedFrom returns what a main package's result can depend on: everything
// its own declarations refer to, plus startup code, in any linked package, that
// shares a package-level variable with it. Startup code that shares none can't
// change the result, unless it changes the process environment.
//
// Leaving out initializers that make no call is safe: without a call none of
// our code runs, so they can't change another variable. If one stores a
// function, only code that uses the variable can run it, and follow includes
// that function when anything reached, or any startup code, uses the variable.
func (g *goCallGraph) reachedFrom(directory string) (map[*goDeclaration]bool, error) {
	start, err := g.load(directory)
	if err != nil {
		return nil, err
	}
	reached := map[*goDeclaration]bool{}
	for _, declarations := range start.named {
		g.follow(reached, declarations...)
	}
	for changed := true; changed; {
		changed = false
		for _, linked := range g.packages {
			for _, startup := range linked.startup {
				if reached[startup] {
					continue
				}
				runs := map[*goDeclaration]bool{}
				g.follow(runs, startup)
				shares := linked == start
				for declaration := range runs {
					if changesProcess(declaration) {
						return nil, fmt.Errorf("startup code in %s changes the process environment", startup.directory)
					}
					shares = shares || declaration.variable && reached[declaration]
				}
				if shares {
					g.follow(reached, startup)
					changed = true
				}
			}
		}
	}
	return reached, nil
}

func changesProcess(declaration *goDeclaration) bool {
	found := false
	for _, node := range declaration.nodes {
		ast.Inspect(node, func(node ast.Node) bool {
			if selector, ok := node.(*ast.SelectorExpr); ok {
				if name, ok := selector.X.(*ast.Ident); ok && declaration.process[name.Name] {
					switch selector.Sel.Name {
					case "Setenv", "Unsetenv", "Clearenv", "Chdir":
						found = true
					}
				}
			}
			return true
		})
	}
	return found
}

// The Yugabyte contracts load baselines rendered by yugabytecontractbaselines.
// Anything that can change a baseline must run every contract.
//
// The code is followed from the program itself, so it can't see:
//   - inside third-party and standard library packages, including global state
//     that startup code changes there. go.mod and go.sum pin third-party versions;
//   - the Go version, which .go-version picks and yugabyte_core leaves out;
//   - files opened at run time, apart from the schemas and layouts checked below.
func TestYugabyteCIRunsForEverythingTheContractBaselinesUse(t *testing.T) {
	core := ciFilterPatterns(t, readCIWorkflow(t), "yugabyte_core")
	check := func(path, why string) {
		if !ciFilterMatches(core, path) {
			t.Errorf("a change to %s doesn't start every Yugabyte contract: %s", path, why)
		}
	}

	const program = "cli/internal/yugabytecontractbaselines"
	if !strings.Contains(readRepoFile(t, "scripts/run-yugabyte-contract-fixture.sh"), "go run ./internal/yugabytecontractbaselines ") {
		t.Fatal("the contract fixture doesn't render its baselines with yugabytecontractbaselines")
	}
	graph := &goCallGraph{root: "../../..", packages: map[string]*goPackage{}, modules: map[string]string{
		"frameworks/cli": "cli",
		"github.com/Livepeer-FrameWorks/monorepo/pkg": "pkg",
	}}
	reached, err := graph.reachedFrom(program)
	if err != nil {
		t.Fatal(err)
	}

	names := map[string][]string{}
	for declaration := range reached {
		names[declaration.directory] = append(names[declaration.directory], declaration.name)
	}
	followed := strings.Join(names["cli/pkg/provisioner"], " ")
	for _, name := range []string{"BuildSchemaItemsForEngine", "parseDatabaseLayout", "tokenizeSQL"} {
		if !strings.Contains(followed, name) {
			t.Errorf("the baseline program's calls weren't followed to %s", name)
		}
	}
	for directory, declarations := range names {
		sort.Strings(declarations)
		why := "the baseline program uses " + strings.Join(declarations[:min(3, len(declarations))], ", ")
		check(directory+"/changed.go", why)
		if directory == "pkg/database/sql" {
			continue // Its embedded files are read by database name, below.
		}
		for _, pattern := range graph.packages[directory].embeds {
			if _, pathOnly, ok := strings.Cut(pattern, ":"); ok {
				pattern = pathOnly
			}
			matches, globErr := filepath.Glob(filepath.Join(graph.root, directory, pattern))
			if globErr != nil || len(matches) == 0 {
				t.Errorf("%s embeds %s, which matches no file: %v", directory, pattern, globErr)
			}
			for _, match := range matches {
				info, statErr := os.Stat(match)
				if statErr != nil {
					t.Fatal(statErr)
				}
				relative, relErr := filepath.Rel(graph.root, match)
				if relErr != nil {
					t.Fatal(relErr)
				}
				file := filepath.ToSlash(relative)
				if info.IsDir() {
					file += "/changed"
				}
				check(file, "the baseline program embeds it")
			}
		}
	}

	for _, database := range releases.ServiceDatabaseNames() {
		for _, file := range []string{"schema/" + database + ".sql", "layout/" + database + ".yaml"} {
			file = "pkg/database/sql/" + file
			readRepoFile(t, file)
			check(file, "the baseline program reads it")
		}
	}
	check("pkg/database/sql/layout/new_database.yaml", "a new database's layout is read too")
	for _, file := range []string{"cli/go.mod", "cli/go.sum", "pkg/go.mod"} {
		check(file, "it picks the versions the baseline program builds with")
	}
}

func TestGoCallGraphFollowsCallsAndStartupCode(t *testing.T) {
	root := t.TempDir()
	for name, source := range map[string]string{
		"main/main.go": `package main
import "example/render"
func main() { render.New().Render() }`,
		"render/render.go": `package render
import ("example/direct"; "example/method"; "example/hook"; alias "example/aliased"; "example/unused"; "example/pure"; _ "example/registers"; _ "example/stored"; _ "example/called")
type R struct{}
func New() Renderer { return &R{} }
type Renderer interface{ Render() }
func (r *R) Render() { direct.Use(); callback(); hook.Run(); _ = alias.Value }
func (R) UnmarshalYAML() { method.Use() }
var callback = func() { direct.Other() }
func notCalled() { unused.Use() }
var unrelated = pure.Value()`,
		"direct/direct.go":   "package direct\nfunc Use() {}\nfunc Other() {}",
		"method/method.go":   "package method\nfunc Use() {}",
		"aliased/aliased.go": "package realname\nconst Value = 1",
		"unused/unused.go":   "package unused\nfunc Use() {}",
		"pure/pure.go":       "package pure\nfunc Value() int { return 1 }",
		"hook/hook.go":       "package hook\nvar hooks []func()\nfunc Add(f func()) { hooks = append(hooks, f) }\nfunc Added(f func()) bool { Add(f); return true }\nfunc Run() { for _, f := range hooks { f() } }",
		"registers/registers.go": `package registers
import ("example/hook"; "example/registered")
func init() { hook.Add(registered.Use) }`,
		"registered/registered.go": "package registered\nfunc Use() {}",
		"stored/stored.go": `package stored
import ("example/hook"; "example/storedonly")
var Named = register
var Literal = func() { register() }
func register() { hook.Add(storedonly.Use) }`,
		"storedonly/storedonly.go": "package storedonly\nfunc Use() {}",
		"called/called.go": `package called
import ("example/hook"; "example/immediate"; "example/nested")
var _ = func() bool { hook.Add(immediate.Use); return true }()
var _ = []any{map[string]any{"a": hook.Added(nested.Use)}}`,
		"immediate/immediate.go": "package immediate\nfunc Use() {}",
		"nested/nested.go":       "package nested\nfunc Use() {}",
		"environment/main.go":    "package main\nimport _ \"example/setsenv\"\nfunc main() {}",
		"setsenv/setsenv.go":     "package setsenv\nimport system \"os\"\nvar _ = system.Setenv(\"A\", \"B\")",
		"assembly/main.go":       "package main\nfunc main()",
		"assembly/main.s":        "TEXT ·main(SB), 4, $0\n\tRET\n",
		"dot/main.go":            "package main\nimport . \"example/direct\"\nfunc main() { Use() }",
	} {
		file := filepath.Join(root, "src", name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	graph := func() *goCallGraph {
		return &goCallGraph{root: root, modules: map[string]string{"example": "src"}, packages: map[string]*goPackage{}}
	}

	reached, err := graph().reachedFrom("src/main")
	if err != nil {
		t.Fatal(err)
	}
	directories := map[string]bool{}
	for declaration := range reached {
		directories[strings.TrimPrefix(declaration.directory, "src/")] = true
	}
	for _, name := range []string{"main", "render", "direct", "method", "aliased", "hook", "registers", "registered", "called", "immediate", "nested"} {
		if !directories[name] {
			t.Errorf("%s can change the result but wasn't reached", name)
		}
	}
	for _, name := range []string{"unused", "pure", "stored", "storedonly"} {
		if directories[name] {
			t.Errorf("%s can't change the result but was reached", name)
		}
	}
	for _, name := range []string{"src/environment", "src/dot", "src/assembly"} {
		if _, err := graph().reachedFrom(name); err == nil {
			t.Errorf("%s can't be followed reliably but wasn't rejected", name)
		}
	}
}
