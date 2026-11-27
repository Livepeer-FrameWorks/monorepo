package control

import (
	"database/sql"
	"testing"
)

func TestBackgroundDBFallsBackToForegroundPool(t *testing.T) {
	prevDB, prevBG := db, bgDB
	t.Cleanup(func() { db, bgDB = prevDB, prevBG })

	foreground, background := &sql.DB{}, &sql.DB{}
	SetDB(foreground)
	SetBackgroundDB(nil)
	if got := backgroundDB(); got != foreground {
		t.Fatalf("backgroundDB() without a background pool = %p, want the SetDB pool %p", got, foreground)
	}

	SetBackgroundDB(background)
	if got := backgroundDB(); got != background {
		t.Fatalf("backgroundDB() = %p, want the background pool %p", got, background)
	}
	if got := GetDB(); got != foreground {
		t.Fatalf("GetDB() = %p, want the foreground pool %p after SetBackgroundDB", got, foreground)
	}
}
