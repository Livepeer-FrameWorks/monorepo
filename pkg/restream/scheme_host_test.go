package restream

import "testing"

func TestSchemeHostKeepsOnlySchemeAndHost(t *testing.T) {
	for _, tc := range []struct {
		raw, scheme, host string
		ok                bool
	}{
		{"rtmp://live.twitch.tv/app/live_123_secret", "rtmp", "live.twitch.tv", true},
		{"RTSP://admin:hunter2@10.0.0.5:554/stream?token=abc", "rtsp", "10.0.0.5:554", true},
		{"srt://[::1]:9000?streamid=publish:key&passphrase=pw", "srt", "[::1]:9000", true},
		{"ts-exec:ffmpeg -i http://x/y -f mpegts -", "ts-exec", "", true},
		{"https://abc.trycloudflare.com/hls/index.m3u8#frag", "https", "abc.trycloudflare.com", true},
		{"rtmp://host/%zz", "rtmp", "", true},
		{"/srv/media/loop.mp4", "", "", false},
		{"", "", "", false},
	} {
		scheme, host, ok := SchemeHost(tc.raw)
		if scheme != tc.scheme || host != tc.host || ok != tc.ok {
			t.Errorf("%q: got (%q, %q, %v), want (%q, %q, %v)", tc.raw, scheme, host, ok, tc.scheme, tc.host, tc.ok)
		}
	}
}
