package dvrprotect

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProtectKeepsTheFirstHoldAndReleaseRemovesTheFile(t *testing.T) {
	dir := t.TempDir()
	if HoldsAny(dir) || Holds(dir, "a.ts") {
		t.Fatal("a directory without a hold file holds nothing")
	}
	first := time.Unix(1000, 0)
	if err := Protect(dir, map[string]string{"a.ts": ReasonUntracked}, first); err != nil {
		t.Fatal(err)
	}
	if err := Protect(dir, map[string]string{"a.ts": ReasonLostLocal, "b.ts": ReasonLostLocal}, first.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	held, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if held["a.ts"] != (Hold{Reason: ReasonUntracked, SinceUnix: 1000}) || held["b.ts"].Reason != ReasonLostLocal {
		t.Fatalf("held = %+v", held)
	}
	released, err := Release(dir, []string{"a.ts", "c.ts"})
	if err != nil || len(released) != 1 || released[0] != "a.ts" {
		t.Fatalf("released %v, %v; want [a.ts]", released, err)
	}
	if !Holds(dir, "b.ts") || Holds(dir, "a.ts") {
		t.Fatal("only b.ts stays held")
	}
	if _, err := Release(dir, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); !os.IsNotExist(err) {
		t.Fatalf("hold file left after releasing every hold: %v", err)
	}
}

func TestAnUnreadableHoldFileHoldsEveryFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("{torn"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !Holds(dir, "any.ts") || !HoldsAny(dir) {
		t.Fatal("an unreadable hold file must hold every file")
	}
	if err := Protect(dir, map[string]string{"a.ts": ReasonUntracked}, time.Now()); err == nil {
		t.Fatal("protecting over an unreadable hold file must fail instead of replacing it")
	}
}
