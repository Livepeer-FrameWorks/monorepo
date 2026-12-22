package abuse

import (
	"slices"
	"testing"
)

func TestMatchRestreamHost(t *testing.T) {
	cases := map[string]string{
		"xtreamcast.example:8080":   "xtream",
		"live.XTREAM-codes.tv":      "xtream",
		"best-iptv.example":         "iptv",
		"portal.stalker-mw.example": "stalker",
		"panel.xui.one":             "xui.one",
		"[2001:db8::1]:1935":        "",
		"live.twitch.tv":            "",
		"a.rtmp.youtube.com":        "",
		"":                          "",
	}
	for host, want := range cases {
		if got := MatchRestreamHost(host); got != want {
			t.Errorf("MatchRestreamHost(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestMatchTitleKeywords(t *testing.T) {
	cases := []struct {
		texts []string
		want  []string
	}{
		{[]string{"beIN SPORTS 1 HD"}, []string{"bein"}},
		{[]string{"Arsenal vs Chelsea | Sky Sports Main Event"}, []string{"sky sports", "vs"}},
		{[]string{"SABONG LIVE - Meron / Wala"}, []string{"meron", "sabong"}},
		{[]string{"Canal+ Sport", "stream-1"}, []string{"canal+"}},
		{[]string{"UFC 300 PPV"}, []string{"ppv", "ufc"}},
		{[]string{"Live TV 24/7"}, []string{"live tv"}},
		{[]string{"Sunday service"}, nil},
		{[]string{"versus mode gameplay", "obvs"}, nil},
		{[]string{"espnews", "dazning"}, nil},
	}
	for _, tc := range cases {
		if got := MatchTitleKeywords(tc.texts...); !slices.Equal(got, tc.want) {
			t.Errorf("MatchTitleKeywords(%q) = %q, want %q", tc.texts, got, tc.want)
		}
	}
}

func TestMatchRestreamHostReadsEverySpelling(t *testing.T) {
	for _, host := range []string{"\uff49ptv.example", "ip\u00adtv.example", "xui\u3002one", "ipt\u200bv\uff0eexample:8080"} {
		if MatchRestreamHost(host) == "" {
			t.Errorf("MatchRestreamHost(%+q) found no pattern", host)
		}
	}
}
