package dvrprotect

import (
	"fmt"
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
	if _, err := Release(dir, []string{"b.ts"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, FileName)); !os.IsNotExist(err) {
		t.Fatalf("hold file left after releasing every hold: %v", err)
	}
}

// An operator release is remembered, so a later reconciliation pass does not hold the file again.
func TestOperatorReleaseIsNotUndoneByTheNextPass(t *testing.T) {
	dir := t.TempDir()
	if err := Protect(dir, map[string]string{"a.ts": ReasonUntracked, "b.ts": ReasonUntracked}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := ReleaseByOperator(dir, []string{"a.ts"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := Protect(dir, map[string]string{"a.ts": ReasonUntracked, "b.ts": ReasonUntracked}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if Holds(dir, "a.ts") || !Holds(dir, "b.ts") {
		t.Fatal("the next pass held the released a.ts again, or dropped b.ts")
	}
	if _, err := ReleaseByOperator(dir, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := Set(dir, map[string]string{"b.ts": ReasonUntracked, "c.ts": ReasonUntracked}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if HoldsAny(dir) {
		t.Fatal("a recording the operator released as a whole was held again")
	}
}

// Past MaxHolds names the hold file holds everything in a few bytes; a pass whose holds fit lists them again.
func TestHoldFileIsBoundedByHoldingEverythingPastTheCap(t *testing.T) {
	dir := t.TempDir()
	reasons := make(map[string]string, MaxHolds+1)
	for i := 0; i <= MaxHolds; i++ {
		reasons[fmt.Sprintf("seg_00_%d.ts", i)] = ReasonUntracked
	}
	if err := Protect(dir, reasons, time.Now()); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, FileName))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 1024 {
		t.Fatalf("hold file is %d bytes past the cap, want the bounded HoldAll form", info.Size())
	}
	if !HoldsAll(dir) || !Holds(dir, "any_other.ts") {
		t.Fatal("past the cap every file of the directory must be held")
	}
	if released, _ := Release(dir, []string{"seg_00_1.ts"}); len(released) != 0 {
		t.Fatalf("an automatic release under HoldAll released %v", released)
	}
	if err := Set(dir, map[string]string{"seg_00_1.ts": ReasonUntracked}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if HoldsAll(dir) || !Holds(dir, "seg_00_1.ts") || Holds(dir, "seg_00_2.ts") {
		t.Fatal("a pass whose holds fit the cap must list them by name again")
	}
}

func TestAnUnreadableHoldFileHoldsEveryFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, FileName), []byte("{torn"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !Holds(dir, "any.ts") || !HoldsAny(dir) || !HoldsAll(dir) {
		t.Fatal("an unreadable hold file must hold every file")
	}
	if err := Protect(dir, map[string]string{"a.ts": ReasonUntracked}, time.Now()); err == nil {
		t.Fatal("protecting over an unreadable hold file must fail instead of replacing it")
	}
	if err := Set(dir, map[string]string{"a.ts": ReasonUntracked}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if !Holds(dir, "a.ts") || Holds(dir, "b.ts") {
		t.Fatal("a full pass replaces an unreadable hold file with the holds it found")
	}
}

// A crash halfway through a write leaves the temp file beside the intact previous hold file; the previous holds stay
// in force and the next write removes the leftover.
func TestACrashHalfwayThroughAWriteKeepsThePreviousHolds(t *testing.T) {
	dir := t.TempDir()
	if err := Protect(dir, map[string]string{"a.ts": ReasonUntracked}, time.Now()); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(dir, FileName+".tmp-123")
	if err := os.WriteFile(leftover, []byte(`{"segments":{"a.ts":{"rea`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !Holds(dir, "a.ts") || Holds(dir, "b.ts") {
		t.Fatal("the previous hold file must stay in force beside a torn temp file")
	}
	if err := Protect(dir, map[string]string{"b.ts": ReasonUntracked}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(leftover); !os.IsNotExist(err) {
		t.Fatal("the next write must remove a temp file a crash left behind")
	}
	if !Holds(dir, "a.ts") || !Holds(dir, "b.ts") {
		t.Fatal("holds lost across the crash")
	}
}
