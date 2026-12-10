package dvrpolicy

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestValidChapterInterval(t *testing.T) {
	for _, tc := range []struct {
		seconds int32
		want    bool
	}{
		{-1, false},
		{0, false},
		{LongestSegmentDurationSeconds - 1, false},
		{LongestSegmentDurationSeconds, true},
		{120, true},
		{600, true},
		{1800, true},
		{86400, true},
		{PlatformAbsoluteMaxSeconds, true},
		{PlatformAbsoluteMaxSeconds + 1, false},
	} {
		if got := ValidChapterInterval(tc.seconds); got != tc.want {
			t.Errorf("ValidChapterInterval(%d) = %v, want %v", tc.seconds, got, tc.want)
		}
	}
}

// The Commodore streams CHECK and its migration hold the same chapter bounds as
// the API, so a write the API accepts is never refused by the database.
func TestChapterIntervalCheckMatchesBounds(t *testing.T) {
	want := regexp.MustCompile(fmt.Sprintf(
		`dvr_chapter_interval_seconds >= %d\s+AND dvr_chapter_interval_seconds <= %d\)`,
		MinChapterIntervalSeconds, MaxChapterIntervalSeconds))
	for _, rel := range []string{
		"../database/sql/schema/commodore.sql",
		"../database/sql/migrations/commodore/v0.3.18/expand/001_dvr_chapter_interval_bounds.sql",
	} {
		body, err := os.ReadFile(filepath.FromSlash(rel))
		if err != nil {
			t.Fatal(err)
		}
		if !want.Match(body) {
			t.Errorf("%s: chk_streams_chapter_interval does not hold [%d, %d]", rel, MinChapterIntervalSeconds, MaxChapterIntervalSeconds)
		}
	}
}

// The web app's stream editor bounds its fixed chapter interval input by the
// same values the API accepts, so it never offers an interval the API refuses.
func TestWebAppChapterIntervalInputMatchesBounds(t *testing.T) {
	body, err := os.ReadFile(filepath.FromSlash("../../website_application/src/lib/components/stream-details/StreamEditModal.svelte"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(fmt.Sprintf(`const MIN_CHAPTER_INTERVAL_SECONDS = %d;`, MinChapterIntervalSeconds)),
		regexp.MustCompile(fmt.Sprintf(`const MAX_CHAPTER_INTERVAL_SECONDS = %d \* 3600;`, MaxChapterIntervalSeconds/3600)),
	} {
		if !want.Match(body) {
			t.Errorf("StreamEditModal.svelte does not declare %s", want)
		}
	}
	if MaxChapterIntervalSeconds%3600 != 0 {
		t.Fatalf("MaxChapterIntervalSeconds %d is not a whole number of hours", MaxChapterIntervalSeconds)
	}
}
