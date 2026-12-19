package artifacts

import (
	"strings"
	"testing"
	"time"
)

func TestDownloadFilename(t *testing.T) {
	start := time.Date(2026, 12, 18, 21, 30, 0, 0, time.UTC)
	for _, test := range []struct {
		name, kind, title string
		start, end        time.Time
		key, want         string
	}{
		{"chapter span on one day", "chapter", "Friday Show", start, start.Add(2 * time.Hour),
			"vod/t/h/h.mkv.att-3", "Friday Show 2026-12-18 2130-2330 UTC.mkv"},
		{"chapter across midnight", "chapter", "Friday Show", start, start.Add(4 * time.Hour),
			"vod/t/h/h.mkv", "Friday Show 2026-12-18 2130 - 2026-12-19 0130 UTC.mkv"},
		{"span in another zone is named in UTC", "clip", "Goal", start.In(time.FixedZone("CET", 3600)), start.Add(90 * time.Second),
			"clips/t/s/h.mp4", "Goal 2026-12-18 2130-2131 UTC.mp4"},
		{"start only", "clip", "Goal", start, time.Time{}, "clips/t/s/h.mkv", "Goal 2026-12-18 2130 UTC.mkv"},
		{"media-time offsets name no date", "clip", "Goal", time.UnixMilli(30_000), time.UnixMilli(60_000), "clips/t/s/h.mkv", "Goal.mkv"},
		{"upload without span", "vod", "Keynote", time.Time{}, time.Time{}, "vod/t/h/processed.mkv.att-1", "Keynote.mkv"},
		{"path and control characters are dropped", "clip", "../a/b\\c:d*e?\"f<g>h|i\x00j\nk", time.Time{}, time.Time{}, "clips/t/s/h.mkv", "a b c d e f g h i j k.mkv"},
		{"leading dots and spaces are dropped", "vod", " ...hidden ", time.Time{}, time.Time{}, "vod/t/h/h.mkv", "hidden.mkv"},
		{"unicode titles are kept", "chapter", "Émission du soir 夜", time.Time{}, time.Time{}, "vod/t/h/h.mkv", "Émission du soir 夜.mkv"},
		{"untitled chapter", "chapter", "  ", start, start.Add(time.Hour), "vod/t/h/h.mkv", "Recording 2026-12-18 2130-2230 UTC.mkv"},
		{"untitled clip", "clip", "", time.Time{}, time.Time{}, "clips/t/s/h.webm", "Clip.webm"},
		{"untitled upload", "vod", "", time.Time{}, time.Time{}, "vod/t/h/h.mp4", "Video.mp4"},
		{"index sidecar is never the extension", "chapter", "Show", time.Time{}, time.Time{}, "vod/t/h/h.mkv.dtsh", "Show.mkv"},
		{"unknown extension", "vod", "Show", time.Time{}, time.Time{}, "vod/t/h/h.weird-extension", "Show"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := DownloadFilename(test.kind, test.title, test.start, test.end, test.key); got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
	long := DownloadFilename("clip", strings.Repeat("Ä", 300), start, start.Add(time.Minute), "clips/t/s/h.mkv")
	if !strings.HasSuffix(long, " 2026-12-18 2130-2131 UTC.mkv") || len([]rune(long)) > 160 {
		t.Fatalf("long title not shortened before the span: %q (%d runes)", long, len([]rune(long)))
	}
}
