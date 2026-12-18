package jobs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Foghorn starts every job in the same second. A job loop on a plain
// time.Ticker keeps that start as its phase, so every job of one interval
// ticks at the same instant and they queue for the seven background
// connections together (prod foghorn-us 2026-12-18: 10-16 waiters at
// hh:mm:44.5 every minute, 39 at the 5-minute ticks). Job loops tick through
// NewJobTicker instead.
func TestJobLoopsDoNotTickOnTheirStartPhase(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "job_ticker.go" {
			continue
		}
		src, readErr := os.ReadFile(name)
		if readErr != nil {
			t.Fatal(readErr)
		}
		file, parseErr := parser.ParseFile(fset, name, src, 0)
		if parseErr != nil {
			t.Fatal(parseErr)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "time" && sel.Sel.Name == "NewTicker" {
				t.Errorf("%s: job loop ticks on time.NewTicker; use NewJobTicker", fset.Position(call.Pos()))
			}
			return true
		})
	}
}

// Two jobs of one interval started together tick at different moments, each
// first tick no later than a plain ticker's, and never before notBefore.
func TestJobTickersOfOneIntervalTickApart(t *testing.T) {
	const interval = 400 * time.Millisecond
	start := time.Now()
	first := NewJobTicker("stream-cleanup", interval, 0)
	defer first.Stop()
	second := NewJobTicker("stale-freeze-cleanup", interval, 0)
	defer second.Stop()
	late := NewJobTicker("chapter-sweeper", interval, 3*interval/2)
	defer late.Stop()

	a := (<-first.C).Sub(start)
	b := (<-second.C).Sub(start)
	c := (<-late.C).Sub(start)
	if a > interval+50*time.Millisecond || b > interval+50*time.Millisecond {
		t.Fatalf("first ticks at %s and %s, want each within the %s interval", a, b, interval)
	}
	if gap := (a - b).Abs(); gap < 20*time.Millisecond {
		t.Fatalf("jobs ticked %s apart, want different phases", gap)
	}
	if c < 3*interval/2 {
		t.Fatalf("first tick at %s, before its notBefore %s", c, 3*interval/2)
	}
	if next := (<-first.C).Sub(start) - a; next < interval-50*time.Millisecond || next > interval+50*time.Millisecond {
		t.Fatalf("second tick %s after the first, want %s", next, interval)
	}
}
