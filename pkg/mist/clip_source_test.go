package mist

import (
	"testing"
	"time"
)

func TestClipSourceExpiresAt(t *testing.T) {
	for name, tc := range map[string]struct {
		params   map[string]string
		at       time.Time
		expiring bool
	}{
		"named":            {map[string]string{"source_kind": "dvr_rolling", "source_stream_name": "s", "source_expires_unix": "5000"}, time.Unix(5000, 0), true},
		"live from start":  {map[string]string{"source_kind": "live", "source_stream_name": "s", "source_start_unix": "1000"}, time.Unix(1120, 0), true},
		"unlimited window": {map[string]string{"source_kind": "dvr_rolling", "source_stream_name": "s", "source_start_unix": "1000"}, time.Time{}, true},
		"chapter":          {map[string]string{"source_kind": "chapter", "source_stream_name": "s", "source_expires_unix": "5000"}, time.Time{}, false},
	} {
		if at, expiring := ClipSourceExpiresAt(tc.params); !at.Equal(tc.at) || expiring != tc.expiring {
			t.Errorf("%s = %v, %v, want %v, %v", name, at, expiring, tc.at, tc.expiring)
		}
	}
}
