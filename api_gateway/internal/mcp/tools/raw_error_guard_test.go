package tools

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// A tool or resource must not put an error's own text in its answer: it can
// name hosts, queries and files. toolRPCError, toolFailure and
// gatewayerrors.PublicMessage or Report show what a caller may read; a resource
// returns its error and the server cleans it.
func TestToolsAndResourcesNeverAnswerWithRawErrorText(t *testing.T) {
	var files []string
	for _, pattern := range []string{"*.go", "../resources/*.go"} {
		matches, err := filepath.Glob(pattern)
		if err != nil || len(matches) == 0 {
			t.Fatalf("no files for %s: %v", pattern, err)
		}
		files = append(files, matches...)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		for _, finding := range rawErrorAnswers(t, file, nil) {
			t.Error(finding)
		}
	}
}

func TestRawErrorGuardFindsEachForm(t *testing.T) {
	const source = `package tools
func f() {
	_ = toolError(err.Error())
	_ = toolError(fmt.Sprintf("failed: %v", createErr))
	_ = Result{Error: fmt.Sprint(err)}
	_ = toolError("failed: " + status.Convert(err).Message())
	_ = func() (a, b any, c error) { return nil, nil, err }
	_ = toolError(gatewayerrors.PublicMessage(err))
	logger.WithError(err).Warn("failed")
	_ = fmt.Errorf("failed: %w", err)
}`
	if found := rawErrorAnswers(t, "sample.go", source); len(found) != 5 {
		t.Fatalf("found %d raw answers, want 5: %v", len(found), found)
	}
}

func rawErrorAnswers(t *testing.T, file string, source any) (findings []string) {
	t.Helper()
	files := token.NewFileSet()
	parsed, err := parser.ParseFile(files, file, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	report := func(node ast.Node, form string) {
		findings = append(findings, files.Position(node.Pos()).String()+": "+form)
	}
	ast.Inspect(parsed, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.ReturnStmt:
			// A resource handler has two results, a tool handler three. One that
			// passes on another helper's result does not start with nil.
			if len(typed.Results) == 3 && isNil(typed.Results[0]) && isErrorName(typed.Results[2]) {
				report(typed, "tool returns a raw error; use toolRPCError")
			}
		case *ast.CallExpr:
			name := calledName(typed)
			switch {
			case name == "panic":
				return false
			case name == "Error" && len(typed.Args) == 0:
				report(typed, "uses an error's raw text")
			case name == "Message" && len(typed.Args) == 0 && convertsStatus(typed):
				report(typed, "uses a status's raw text")
			case strings.HasPrefix(name, "Sprint"), name == "toolError":
				for _, arg := range typed.Args {
					if isErrorName(arg) {
						report(typed, name+" formats a raw error")
						break
					}
				}
			}
		}
		return true
	})
	return findings
}

func calledName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	}
	return ""
}

func convertsStatus(call *ast.CallExpr) bool {
	selector, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	inner, ok := selector.X.(*ast.CallExpr)
	return ok && calledName(inner) == "Convert"
}

func isNil(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == "nil"
}

func isErrorName(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && (ident.Name == "err" || strings.HasSuffix(ident.Name, "Err"))
}
