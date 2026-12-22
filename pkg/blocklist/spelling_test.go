package blocklist

import "testing"

// spellings of blocked.example that DNS software reads as the same name.
var blockedSpellings = []string{
	"blocked.example", "BLOCKED.example", "blocked.example.", "blocked\u3002example", "blocked\uff0eexample", "blocked\uff61example",
	"blocked.example\u3002", "\uff42\uff4c\uff4f\uff43\uff4b\uff45\uff44.example", "blo\u00adcked.example", "blo\u200bcked.example",
	"blo\u2060cked.example", "blo\ufeffcked.example", "blo\ufe0fcked.example", "sub\u3002blocked\uff0eexample",
}

func TestHostEntriesMatchEverySpelling(t *testing.T) {
	for _, typ := range []Type{TargetHost, ReferrerHost} {
		snapshot := NewSnapshot([]Entry{{ID: "ascii", Type: typ, Value: "blocked.example"}, {ID: "idn", Type: typ, Value: "xn--mnchen-3ya.example"}})
		for _, host := range blockedSpellings {
			if id, _ := snapshot.MatchHost(typ, host); id != "ascii" {
				t.Errorf("MatchHost(%s, %+q) = %q, want the entry", typ, host, id)
			}
			if !HostMatches("blocked.example", host) || !EmailDomainMatches("blocked.example", "user@"+host) {
				t.Errorf("HostMatches or EmailDomainMatches missed %+q", host)
			}
			if id, _ := snapshot.MatchHost(typ, URIHost("rtmp://"+host+"/live/key")); id != "ascii" {
				t.Errorf("a URI on %+q = %q, want the entry", host, id)
			}
		}
		for _, host := range []string{"m\u00fcnchen.example", "M\u00dcNCHEN.example", "mu\u0308nchen\u3002example", "xn--mnchen-3ya.example", "a.m\u00fcnchen.example"} {
			if id, _ := snapshot.MatchHost(typ, host); id != "idn" {
				t.Errorf("MatchHost(%s, %+q) = %q, want the punycode entry", typ, host, id)
			}
		}
		if id, blocked := snapshot.MatchHost(typ, "m\u00fcnster.example"); blocked {
			t.Errorf("an unlisted internationalized name matched %q", id)
		}
	}
}

// Entries stored before names were normalized still match every spelling.
func TestStoredEntriesInAnotherSpellingMatch(t *testing.T) {
	for _, stored := range append([]string{}, blockedSpellings[:13]...) {
		snapshot := NewSnapshot([]Entry{{ID: "old", Type: TargetHost, Value: stored}})
		if id, _ := snapshot.MatchHost(TargetHost, "live.blocked.example"); id != "old" || !HostMatches(stored, "live.blocked.example") {
			t.Errorf("stored entry %+q does not match its plain spelling", stored)
		}
	}
	snapshot := NewSnapshot([]Entry{{ID: "old", Type: TargetHost, Value: "m\u00fcnchen.example"}})
	if id, _ := snapshot.MatchHost(TargetHost, "xn--mnchen-3ya.example"); id != "old" {
		t.Error("stored Unicode entry does not match the punycode spelling")
	}
}

// A name without a canonical form is never reported as not blocked.
func TestNamesWithoutACanonicalFormAreBlocked(t *testing.T) {
	snapshot := NewSnapshot([]Entry{{ID: "entry", Type: TargetHost, Value: "blocked.example"}})
	for _, host := range []string{"blo\u200dcked.example", "blo\u200ccked.example", "blo\u202ecked.example"} {
		if _, blocked := snapshot.MatchHost(TargetHost, host); !blocked {
			t.Errorf("%+q passed as not blocked", host)
		}
		if _, blocked := snapshot.MatchHost(ReferrerHost, host); blocked {
			t.Errorf("%+q is refused for a type without entries", host)
		}
	}
	if id, _ := snapshot.MatchHost(TargetHost, "x\u200dy.blocked.example"); id != "entry" {
		t.Errorf("subdomain without a canonical form = %q, want the entry of its parent", id)
	}
}

func TestNormalizeStoresOneFormOfAName(t *testing.T) {
	for _, typ := range []Type{TargetHost, ReferrerHost, EmailDomain} {
		for in, want := range map[string]string{
			"blocked\u3002example": "blocked.example", "*\uff0eblocked.example": "blocked.example", "\uff42locked.example.": "blocked.example",
			"M\u00fcnchen.example": "xn--mnchen-3ya.example", "\uff1192.0.2.9": "192.0.2.9",
		} {
			if got, err := Normalize(typ, in); err != nil || got != want {
				t.Errorf("Normalize(%s, %+q) = %q, %v; want %q", typ, in, got, err, want)
			}
		}
		if got, err := Normalize(typ, "blo\u200dcked.example"); err == nil {
			t.Errorf("Normalize(%s) accepted a name without a canonical form as %+q", typ, got)
		}
	}
	for in, want := range map[string]string{"User@blocked\u3002example": "user@blocked.example", "us\u00ader@M\u00fcnchen.example": "user@xn--mnchen-3ya.example"} {
		if got, err := Normalize(Email, in); err != nil || got != want {
			t.Errorf("Normalize(email, %+q) = %+q, %v; want %q", in, got, err, want)
		}
	}
	if got, err := Normalize(Email, "user@blo\u200dcked.example"); err == nil {
		t.Errorf("Normalize(email) accepted a domain without a canonical form as %+q", got)
	}
}
