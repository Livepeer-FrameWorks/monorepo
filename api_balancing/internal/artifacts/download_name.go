package artifacts

import (
	"path"
	"regexp"
	"strings"
	"time"
	"unicode"
)

const downloadTitleMaxRunes = 100

var downloadExtension = regexp.MustCompile(`^\.[a-z0-9]{1,5}$`)

// wallClockFloor separates wall-clock instants from media-timeline offsets,
// which name no date.
var wallClockFloor = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

// DownloadFilename names a customer or operator download of a stored clip,
// chapter, or VOD: the sanitized title, the recorded span in UTC when it is a
// wall-clock span, and the extension of the stored container. The result holds
// no path separators, control characters, or characters Windows refuses.
func DownloadFilename(kind, title string, startsAt, endsAt time.Time, objectKey string) string {
	name := sanitizeDownloadTitle(title)
	if name == "" {
		switch kind {
		case "chapter":
			name = "Recording"
		case "clip":
			name = "Clip"
		case "vod":
			name = "Video"
		default:
			name = "Media"
		}
	}
	if span := downloadSpan(startsAt, endsAt); span != "" {
		name += " " + span
	}
	ext := strings.ToLower(path.Ext(CanonicalObjectKey(objectKey)))
	if downloadExtension.MatchString(ext) {
		name += ext
	}
	return name
}

func sanitizeDownloadTitle(title string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || strings.ContainsRune(" -_.,()&+'!#", r) {
			return r
		}
		return ' '
	}, title)
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	cleaned = strings.TrimLeft(cleaned, ". ")
	if runes := []rune(cleaned); len(runes) > downloadTitleMaxRunes {
		cleaned = string(runes[:downloadTitleMaxRunes])
	}
	return strings.TrimRight(cleaned, ". ")
}

func downloadSpan(startsAt, endsAt time.Time) string {
	if startsAt.Before(wallClockFloor) {
		return ""
	}
	start := startsAt.UTC()
	if !endsAt.After(start) {
		return start.Format("2006-01-02 1504") + " UTC"
	}
	end := endsAt.UTC()
	if start.Format(time.DateOnly) == end.Format(time.DateOnly) {
		return start.Format("2006-01-02 1504") + "-" + end.Format("1504") + " UTC"
	}
	return start.Format("2006-01-02 1504") + " - " + end.Format("2006-01-02 1504") + " UTC"
}
