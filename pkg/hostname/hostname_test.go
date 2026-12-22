package hostname

import (
	"errors"
	"slices"
	"testing"
)

func TestNormalizeGivesEverySpellingOneForm(t *testing.T) {
	for want, spellings := range map[string][]string{
		"blocked.example": {
			"blocked.example", " Blocked.EXAMPLE ", "blocked.example.",
			"blocked\u3002example", "blocked\uff0eexample", "blocked\uff61example", "blocked.example\u3002",
			"\uff42\uff4c\uff4f\uff43\uff4b\uff45\uff44.example", "\uff22locked.example",
			"blo\u00adcked.example", "blo\u200bcked.example", "blo\u2060cked.example", "blo\ufeffcked.example",
			"blo\ufe0fcked.example", "blo\U000e0100cked.example", "blo\u034fcked.example", "blocked\u200b\uff0eexample",
		},
		"xn--mnchen-3ya.de": {
			"m\u00fcnchen.de", "M\u00dcNCHEN.de", "mu\u0308nchen\u3002de", "xn--mnchen-3ya.de", "XN--MNCHEN-3YA.DE.",
		},
		"xn--strae-oqa.example": {"stra\u00dfe.example"},
		"a_b.xn--mnchen-3ya.de": {"a_b.m\u00fcnchen.de"},
		"r3---sn-a_b.example":   {"r3---sn-a_b.example"},
		"localhost":             {"localhost", "\uff4cocalhost"},
		"127.0.0.1":             {"127.0.0.1", "\uff1127.0.0.1", "127\u30020\u30020\u30021", "::ffff:127.0.0.1"},
		"2001:db8::1":           {"2001:db8::1", "[2001:DB8::1]", "2001:db8::1%eth0"},
	} {
		for _, spelling := range spellings {
			if got, err := Normalize(spelling); err != nil || got != want {
				t.Errorf("Normalize(%+q) = %q, %v; want %q", spelling, got, err, want)
			}
		}
	}
}

func TestNormalizeRefusesNamesWithoutACanonicalForm(t *testing.T) {
	for _, name := range []string{
		"", " ", ".", "\u3002", "\u00ad.example", "a..b", "a\u3002\u3002b", "xn--.example",
		"blo\u200ccked.example", "blo\u200dcked.example", "blo\u202ecked.example", "blo\u180ecked.example", "blo\u061ccked.example",
		"blo\u3164cked.example", "\u0378.example", "\xff.example", "xn--zzzzzzzz.example",
		"a b.example", "a\uff0fb.example", "a\uff20b.example", "a@b.example", "b.example:80", "a\u00a0b.example", "a\x00b.example",
	} {
		if got, err := Normalize(name); !errors.Is(err, ErrInvalid) {
			t.Errorf("Normalize(%+q) = %q, %v; want ErrInvalid", name, got, err)
		}
	}
}

func TestComparableKeepsParentDomainsOfAnInvalidName(t *testing.T) {
	for in, want := range map[string]string{
		"blo\u200dcked.\uff42ad\u3002example": "blo\u200dcked.bad.example",
		"a..Blocked.example.":                 "a..blocked.example",
		"M\u00fcnchen.de":                     "xn--mnchen-3ya.de",
		"":                                    "",
	} {
		if got := Comparable(in); got != want {
			t.Errorf("Comparable(%+q) = %+q, want %+q", in, got, want)
		}
	}
}

func TestNormalizeAddress(t *testing.T) {
	for in, want := range map[string]string{
		" User+Tag@Blocked\u3002Example. ":             "user+tag@blocked.example",
		"user@M\u00fcnchen.de":                         "user@xn--mnchen-3ya.de",
		"\uff55\uff53\uff45\uff52@blocked.example":     "user@blocked.example",
		"us\u00ader@blocked.example":                   "user@blocked.example",
		"us\u200b\u2060\ufeff\ufe0fer@blocked.example": "user@blocked.example",
		"J\u00d6RG@blocked.example":                    "j\u00f6rg@blocked.example",
		"jo\u0308rg@blocked.example":                   "j\u00f6rg@blocked.example",
		"\u7528\u6237@blocked.example":                 "\u7528\u6237@blocked.example",
		"user@[192.0.2.7]":                             "user@[192.0.2.7]",
		`"a@b"@blocked.example`:                        `"a@b"@blocked.example`,
	} {
		got, err := NormalizeAddress(in)
		if err != nil || got != want {
			t.Errorf("NormalizeAddress(%+q) = %+q, %v; want %+q", in, got, err, want)
			continue
		}
		if again, againErr := NormalizeAddress(got); againErr != nil || again != got {
			t.Errorf("NormalizeAddress(%+q) is not stable: %+q, %v", got, again, againErr)
		}
	}
	for _, in := range []string{
		"", "user", "@blocked.example", "user@", "user\uff20blocked.example", "x@user\uff20blocked.example",
		"us\u200der@blocked.example", "us\u200cer@blocked.example", "us\u202eer@blocked.example", "\u00ad@blocked.example",
		"\uff55\u3000x@blocked.example", "us\x01er@blocked.example", "\xff@blocked.example", "user@blo\u200dcked.example",
	} {
		if got, err := NormalizeAddress(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("NormalizeAddress(%+q) = %+q, %v; want ErrInvalid", in, got, err)
		}
	}
}

func TestAddressSpellings(t *testing.T) {
	for in, want := range map[string][]string{
		"User@Example.com":          {"user@example.com"},
		"user@M\u00fcnchen.de":      {"user@m\u00fcnchen.de", "user@xn--mnchen-3ya.de"},
		"user@xn--mnchen-3ya.de":    {"user@xn--mnchen-3ya.de", "user@m\u00fcnchen.de"},
		"user@blocked\u3002example": {"user@blocked\u3002example", "user@blocked.example"},
		"no-domain":                 {"no-domain"},
		" ":                         nil,
	} {
		if got := AddressSpellings(in); !slices.Equal(got, want) {
			t.Errorf("AddressSpellings(%+q) = %+q, want %+q", in, got, want)
		}
	}
	if got := AddressVariants("user@blocked.example"); !slices.Contains(got, "user@blocked\u3002example") || !slices.Contains(got, "user@blocked\uff61example") {
		t.Errorf("AddressVariants = %+q, want the ideographic full stops", got)
	}
}

func TestNormalizeURIChangesOnlyTheHost(t *testing.T) {
	for in, want := range map[string]string{
		"rtmp://blocked\u3002example/app/K\u00e9y%2F?a=\u3002": "rtmp://blocked.example/app/K\u00e9y%2F?a=\u3002",
		"rtmp://blocked%E3%80%82example/app":                   "rtmp://blocked.example/app",
		"srt://u:p@m\u00fcnchen.de:9000?streamid=x":            "srt://u:p@xn--mnchen-3ya.de:9000?streamid=x",
		"rtmp://\uff1127.0.0.1:1935/a":                         "rtmp://127.0.0.1:1935/a",
		"RTMP://Live.Example.com./a":                           "RTMP://Live.Example.com./a",
		"rtmp://[2001:db8::1]:443/a":                           "rtmp://[2001:db8::1]:443/a",
		"/srv/\u00fc.mp4":                                      "/srv/\u00fc.mp4",
		"":                                                     "",
	} {
		if got, err := NormalizeURI(in); err != nil || got != want {
			t.Errorf("NormalizeURI(%+q) = %+q, %v; want %+q", in, got, err, want)
		}
	}
	if _, err := NormalizeURI("rtmp://blo\u200dcked.example/secret"); !errors.Is(err, ErrInvalid) {
		t.Errorf("NormalizeURI accepted a host without a canonical form: %v", err)
	}
}
