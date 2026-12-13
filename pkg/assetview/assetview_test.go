package assetview

import (
	"testing"
	"time"
)

func TestSignVerify(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	grant := Sign("current", "stream-1", now.Add(TTL))
	if !Verify([]string{"current"}, "stream-1", grant, now) {
		t.Fatal("fresh grant refused")
	}
	if !Verify([]string{"next", "current"}, "stream-1", grant, now) {
		t.Fatal("grant refused while the token rotates")
	}
	if Verify([]string{"current"}, "stream-2", grant, now) {
		t.Fatal("grant accepted for another asset")
	}
	if Verify([]string{"other"}, "stream-1", grant, now) {
		t.Fatal("grant accepted under another token")
	}
	if Verify([]string{"current"}, "stream-1", grant, now.Add(TTL+time.Second)) {
		t.Fatal("expired grant accepted")
	}
	if Verify([]string{"current"}, "stream-1", Sign("current", "stream-1", now.Add(24*time.Hour)), now) {
		t.Fatal("grant beyond the TTL accepted")
	}
	for _, bad := range []string{"", "x", "1.zz", "notanumber.00"} {
		if Verify([]string{"current"}, "stream-1", bad, now) {
			t.Fatalf("malformed grant %q accepted", bad)
		}
	}
	if Sign("", "stream-1", now) != "" {
		t.Fatal("grant minted without a token")
	}
}

func TestAppendTo(t *testing.T) {
	if got := AppendTo("https://c/assets/k/poster.jpg", "1.ab"); got != "https://c/assets/k/poster.jpg?operator_view=1.ab" {
		t.Fatal(got)
	}
	if got := AppendTo("https://c/a?x=1", "1.ab"); got != "https://c/a?x=1&operator_view=1.ab" {
		t.Fatal(got)
	}
}
