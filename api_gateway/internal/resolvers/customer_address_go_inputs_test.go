package resolvers

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// goInputs collects the text fields of the Go structs that requests are decoded
// into: the input of an MCP tool, and what a gin handler binds a request to.
type goInputs struct {
	addresses map[string]bool
	inputs    int
	// unresolved lists inputs whose type the scan cannot find.
	unresolved []string
	// followed holds the helper parameters whose callers were looked at.
	followed map[*ast.Ident]bool
}

type goPackage struct {
	name  string
	types map[string]ast.Expr
	files []*ast.File
	set   *token.FileSet
	// siblings are the packages of the same service by name.
	siblings map[string]*goPackage
}

// goSources reads the packages below root that decode requests.
func goSources(t *testing.T, root string) []*goPackage {
	t.Helper()
	files := map[string][]*ast.File{}
	set := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); name == "generated" || name == "node_modules" || name == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, parseErr := parser.ParseFile(set, path, nil, parser.SkipObjectResolution|parser.ParseComments)
		files[filepath.Dir(path)] = append(files[filepath.Dir(path)], file)
		return parseErr
	})
	if err != nil {
		t.Fatal(err)
	}
	var packages []*goPackage
	siblings := map[string]*goPackage{}
	for _, dir := range slices.Sorted(maps.Keys(files)) {
		p := newGoPackage(set, files[dir])
		p.siblings, siblings[p.name] = siblings, p
		packages = append(packages, p)
	}
	return packages
}

func newGoPackage(set *token.FileSet, files []*ast.File) *goPackage {
	p := &goPackage{name: files[0].Name.Name, types: map[string]ast.Expr{}, files: files, set: set}
	for _, file := range files {
		for _, decl := range file.Decls {
			if general, ok := decl.(*ast.GenDecl); ok {
				for _, spec := range general.Specs {
					if named, ok := spec.(*ast.TypeSpec); ok {
						p.types[named.Name.Name] = named.Type
					}
				}
			}
		}
	}
	return p
}

// scan adds the inputs that p's functions decode.
func (in *goInputs) scan(p *goPackage) {
	for _, file := range p.files {
		for _, decl := range file.Decls {
			// A handler is a function or a literal inside one, and a bound
			// variable can be declared outside the literal.
			function, _ := decl.(*ast.FuncDecl)
			ast.Inspect(decl, func(node ast.Node) bool {
				switch typed := node.(type) {
				case *ast.FuncType:
					if input := toolInput(typed); input != nil {
						if function != nil && isTypeParameter(function, input) {
							in.addGenericTool(p, function)
						} else {
							in.add(p, "mcp", input)
						}
					}
				case *ast.CallExpr:
					if bound := boundVariable(typed); bound != nil && function != nil {
						in.addBound(p, function, bound)
					}
				}
				return true
			})
		}
	}
}

// toolInput returns the type of the arguments of an MCP tool handler.
func toolInput(function *ast.FuncType) ast.Expr {
	var params []ast.Expr
	for _, field := range function.Params.List {
		for range max(1, len(field.Names)) {
			params = append(params, field.Type)
		}
	}
	if len(params) != 3 {
		return nil
	}
	request, ok := params[1].(*ast.StarExpr)
	if !ok {
		return nil
	}
	if selector, ok := request.X.(*ast.SelectorExpr); !ok || selector.Sel.Name != "CallToolRequest" {
		return nil
	}
	return params[2]
}

func isTypeParameter(function *ast.FuncDecl, kind ast.Expr) bool {
	name, ok := kind.(*ast.Ident)
	return ok && function.Type.TypeParams != nil && slices.ContainsFunc(function.Type.TypeParams.List, func(field *ast.Field) bool {
		return slices.ContainsFunc(field.Names, func(param *ast.Ident) bool { return param.Name == name.Name })
	})
}

// addGenericTool adds the inputs of tools registered through a generic helper,
// from the handler literals given to it. A resolver method given to it takes an
// input of the public schema, whose fields are registered there.
func (in *goInputs) addGenericTool(p *goPackage, helper *ast.FuncDecl) {
	for _, file := range p.files {
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || calledFunction(call) != helper.Name.Name {
				return true
			}
			for _, argument := range call.Args {
				if literal, isLiteral := argument.(*ast.FuncLit); isLiteral {
					params := literal.Type.Params.List
					in.add(p, "mcp", params[len(params)-1].Type)
				}
			}
			return true
		})
	}
}

var ginBinding = regexp.MustCompile(`^(ShouldBind\w*|MustBindWith|Bind(JSON|Query|Uri|Header|XML|YAML|TOML|With))$`)

// boundVariable returns what a gin binding call decodes a request into.
func boundVariable(call *ast.CallExpr) ast.Expr {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || len(call.Args) == 0 || !ginBinding.MatchString(selector.Sel.Name) {
		return nil
	}
	if address, ok := call.Args[0].(*ast.UnaryExpr); ok && address.Op == token.AND {
		return address.X
	}
	return call.Args[0]
}

func (in *goInputs) addBound(p *goPackage, function *ast.FuncDecl, bound ast.Expr) {
	where := p.name + "." + function.Name.Name
	name, ok := bound.(*ast.Ident)
	if !ok {
		in.unresolved = append(in.unresolved, where)
		return
	}
	// A helper that binds its parameter is judged by what its callers pass.
	position := 0
	for _, field := range function.Type.Params.List {
		for _, param := range field.Names {
			if param.Name != name.Name {
				position++
				continue
			}
			if in.followed[param] {
				return
			}
			in.followed[param] = true
			callers := 0
			for _, file := range p.files {
				for _, decl := range file.Decls {
					caller, isFunction := decl.(*ast.FuncDecl)
					if !isFunction {
						continue
					}
					ast.Inspect(caller, func(node ast.Node) bool {
						call, isCall := node.(*ast.CallExpr)
						if !isCall || position >= len(call.Args) || calledFunction(call) != function.Name.Name {
							return true
						}
						callers++
						argument := call.Args[position]
						if address, isAddress := argument.(*ast.UnaryExpr); isAddress {
							argument = address.X
						}
						in.addBound(p, caller, argument)
						return true
					})
				}
			}
			if callers == 0 {
				in.unresolved = append(in.unresolved, where)
			}
			return
		}
	}
	var declared ast.Expr
	ast.Inspect(function, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.ValueSpec:
			if typed.Type != nil && slices.ContainsFunc(typed.Names, func(ident *ast.Ident) bool { return ident.Name == name.Name }) {
				declared = in.pick(p, where, declared, typed.Type)
			}
		case *ast.AssignStmt:
			if left, isName := typed.Lhs[0].(*ast.Ident); isName && typed.Tok == token.DEFINE && left.Name == name.Name {
				if literal, isLiteral := typed.Rhs[0].(*ast.CompositeLit); isLiteral {
					declared = in.pick(p, where, declared, literal.Type)
				}
			}
		}
		return true
	})
	if declared == nil {
		in.unresolved = append(in.unresolved, where)
	}
}

// pick adds each declaration of a bound name: closures of one function can
// reuse it.
func (in *goInputs) pick(p *goPackage, where string, _, declared ast.Expr) ast.Expr {
	if structure, anonymous := declared.(*ast.StructType); anonymous {
		in.inputs++
		in.fields(p, where, structure, map[string]bool{})
		return declared
	}
	in.add(p, p.name, declared)
	return declared
}

func calledFunction(call *ast.CallExpr) string {
	switch function := call.Fun.(type) {
	case *ast.Ident:
		return function.Name
	case *ast.SelectorExpr:
		return function.Sel.Name
	}
	return ""
}

func (in *goInputs) add(p *goPackage, surface string, input ast.Expr) {
	in.inputs++
	if structure, ok := input.(*ast.StructType); ok && len(structure.Fields.List) == 0 {
		return
	}
	if home, _ := p.named(input); home == nil {
		in.unresolved = append(in.unresolved, surface+" input in "+p.set.Position(input.Pos()).String())
		return
	}
	in.walk(p, surface+".", input, map[string]bool{})
}

// named finds the package and name of a type declared in this service.
func (p *goPackage) named(kind ast.Expr) (*goPackage, string) {
	switch typed := kind.(type) {
	case *ast.Ident:
		if p.types[typed.Name] != nil {
			return p, typed.Name
		}
	case *ast.SelectorExpr:
		if from, ok := typed.X.(*ast.Ident); ok {
			if home := p.siblings[from.Name]; home != nil && home.types[typed.Sel.Name] != nil {
				return home, typed.Sel.Name
			}
		}
	}
	return nil, ""
}

// walk follows a field's type to the structs of the same service it holds.
func (in *goInputs) walk(p *goPackage, owner string, kind ast.Expr, seen map[string]bool) {
	switch typed := kind.(type) {
	case *ast.StarExpr:
		in.walk(p, owner, typed.X, seen)
	case *ast.ArrayType:
		in.walk(p, owner, typed.Elt, seen)
	case *ast.MapType:
		in.walk(p, owner, typed.Value, seen)
	case *ast.StructType:
		in.fields(p, owner, typed, seen)
	case *ast.Ident, *ast.SelectorExpr:
		if home, name := p.named(typed); home != nil && !seen[home.name+"."+name] {
			seen[home.name+"."+name] = true
			surface, _, _ := strings.Cut(owner, ".")
			in.walk(home, surface+"."+name, home.types[name], seen)
		}
	}
}

func (in *goInputs) fields(p *goPackage, owner string, structure *ast.StructType, seen map[string]bool) {
	for _, field := range structure.Fields.List {
		var tag reflect.StructTag
		if field.Tag != nil {
			if raw, err := strconv.Unquote(field.Tag.Value); err == nil {
				tag = reflect.StructTag(raw)
			}
		}
		name, _, _ := strings.Cut(tag.Get("json"), ",")
		if name == "" && len(field.Names) > 0 {
			name = field.Names[0].Name
		}
		if name != "-" && holdsText(field.Type) &&
			takesAddress(name, strings.Join([]string{tag.Get("jsonschema"), field.Doc.Text(), field.Comment.Text()}, " ")) {
			in.addresses[owner+"."+name] = true
		}
		in.walk(p, owner, field.Type, seen)
	}
}

func holdsText(kind ast.Expr) bool {
	switch typed := kind.(type) {
	case *ast.StarExpr:
		return holdsText(typed.X)
	case *ast.ArrayType:
		return holdsText(typed.Elt)
	case *ast.MapType:
		return holdsText(typed.Value)
	case *ast.SelectorExpr:
		return typed.Sel.Name == "RawMessage"
	case *ast.InterfaceType:
		return true
	case *ast.Ident:
		return typed.Name == "string" || typed.Name == "any"
	}
	return false
}

// goAddressInputs scans every service. Each input whose type the scan cannot
// find is an error, so that a new way to decode a request is not missed.
func goAddressInputs(t *testing.T) []string {
	t.Helper()
	roots, err := filepath.Glob("../../../api_*")
	if err != nil || len(roots) < 10 {
		t.Fatalf("services = %v, %v", roots, err)
	}
	in := &goInputs{addresses: map[string]bool{}, followed: map[*ast.Ident]bool{}}
	for _, root := range roots {
		for _, p := range goSources(t, root) {
			in.scan(p)
		}
	}
	for _, input := range in.unresolved {
		t.Errorf("the type of a request input was not found: %s", input)
	}
	if in.inputs < 50 {
		t.Errorf("found %d request inputs, want the MCP tools and REST bodies", in.inputs)
	}
	return slices.Collect(maps.Keys(in.addresses))
}

func TestCustomerAddressInventoryFindsGoInputs(t *testing.T) {
	const source = `package probe
type CaptureInput struct {
	SourceURL string ` + "`json:\"source_url\"`" + `
	Feed      string ` + "`json:\"feed\" jsonschema:\"An https:// location to record\"`" + `
	Title     string ` + "`json:\"title\" jsonschema:\"Display name\"`" + `
	Mirrors   []Mirror ` + "`json:\"mirrors\"`" + `
}
type Mirror struct { Host *string; HostID string }
type Result struct { PlaybackURL string }
func tool(ctx context.Context, req *mcp.CallToolRequest, args CaptureInput) (*mcp.CallToolResult, any, error) { return nil, nil, nil }
func (h *Handler) rest() gin.HandlerFunc {
	return func(c *gin.Context) {
		var body struct { Callback string ` + "`json:\"callback\"`" + ` }
		_ = c.ShouldBindJSON(&body)
	}
}
func bind(c *gin.Context, dst any) { _ = c.BindJSON(dst) }
func helped(c *gin.Context) { m := Mirror{}; bind(c, &m) }
func addTool[In any](run func(context.Context, In) error) {
	register(func(ctx context.Context, _ *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) { return nil, nil, nil })
}
func tools() { addTool(func(ctx context.Context, input Relay) error { return nil }) }
type Relay struct { Endpoint string }
func lost(c *gin.Context) { _ = c.ShouldBindJSON(h.shared) }
`
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "probe.go", source, parser.SkipObjectResolution|parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	in := &goInputs{addresses: map[string]bool{}, followed: map[*ast.Ident]bool{}}
	in.scan(newGoPackage(set, []*ast.File{file}))
	found := slices.Sorted(maps.Keys(in.addresses))
	want := []string{"mcp.CaptureInput.feed", "mcp.CaptureInput.source_url", "mcp.Mirror.Host", "mcp.Relay.Endpoint", "probe.Mirror.Host", "probe.rest.callback"}
	if !slices.Equal(found, want) || !slices.Equal(in.unresolved, []string{"probe.lost"}) {
		t.Errorf("found %v, unresolved %v; want %v and probe.lost", found, in.unresolved, want)
	}
}
