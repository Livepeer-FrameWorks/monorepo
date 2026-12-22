package ux

import "testing"

func TestTextShowsControlCharactersAsEscapes(t *testing.T) {
	for in, want := range map[string]string{
		"Café 直播 | Main":          "Café 直播 | Main",
		"\x1b[2J\x1b[31mok":       `\x1b[2J\x1b[31mok`,
		"a\r\nTENANT suspended\t": `a\r\nTENANT suspended\t`,
		"\u202eabc\u200b":         `\u202eabc\u200b`,
		"\u009b31m":               `\u009b31m`,
	} {
		if got := Text(in); got != want {
			t.Errorf("Text(%q) = %q, want %q", in, got, want)
		}
	}
}
