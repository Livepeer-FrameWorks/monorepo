package grpc

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// thumbsInconsequential returns, per Thumbs process of a rendered config, whether it is
// inconsequential.
func thumbsInconsequential(t *testing.T, processesJSON string) []bool {
	t.Helper()
	var processes []map[string]any
	if err := json.Unmarshal([]byte(processesJSON), &processes); err != nil {
		t.Fatalf("rendered config does not parse: %v (%s)", err, processesJSON)
	}
	var flags []bool
	for _, p := range processes {
		if p["process"] == "Thumbs" {
			flag, _ := p["inconsequential"].(bool)
			flags = append(flags, flag)
		}
	}
	return flags
}

// Mist marks a live stream READY only once every process that is not inconsequential runs, so a
// live Thumbs process that keeps failing would hold back playback. Every live config renders its
// Thumbs inconsequential, whichever source the config came from; other lifecycles keep theirs.
func TestLiveThumbsNeverGatePlayback(t *testing.T) {
	const operatorPolicy = `[{"process":"Thumbs","track_select":"video=maxbps"}]`
	for name, test := range map[string]struct {
		lifecycle      string
		streamOverride string
		abr            string
		want           bool
	}{
		"live tier default":     {lifecycle: "live", abr: "INHERIT", want: true},
		"live with abr off":     {lifecycle: "live", abr: "OFF", want: true},
		"live operator policy":  {lifecycle: "live", abr: "INHERIT", streamOverride: operatorPolicy, want: true},
		"vod keeps its process": {lifecycle: "vod", want: false},
	} {
		t.Run(name, func(t *testing.T) {
			server, mock, done := newMockServer(t)
			defer done()
			server.purserClient = startPurserEntitlementFake(t, ladderPurser(t, ladderTier(true)))
			streamID := ""
			if test.lifecycle == "live" {
				streamID = "s1"
				override := mock.ExpectQuery("GetStreamProcessingOverrides").WithArgs(streamID, testTenantID)
				if test.streamOverride == "" {
					override.WillReturnError(sql.ErrNoRows)
				} else {
					override.WillReturnRows(sqlmock.NewRows([]string{"processes_live", "processes_dvr", "processes_clip", "processes_dvr_finalize", "processes_vod"}).
						AddRow([]byte(test.streamOverride), []byte(`null`), []byte(`null`), []byte(`null`), []byte(`null`)))
				}
				mock.ExpectQuery("GetStreamProcessingChoices").WithArgs(streamID, testTenantID).
					WillReturnRows(sqlmock.NewRows([]string{"live_video_abr", "transcode_ladder"}).AddRow(test.abr, ""))
			}
			if test.streamOverride == "" && test.abr != "OFF" {
				expectTenantLadder(mock, "")
			}
			got, err := server.resolveProcessesJSONStrict(context.Background(), testTenantID, streamID, "", test.lifecycle)
			if err != nil {
				t.Fatal(err)
			}
			flags := thumbsInconsequential(t, got)
			if len(flags) != 1 || flags[0] != test.want {
				t.Fatalf("Thumbs inconsequential = %v, want [%v] (config %s)", flags, test.want, got)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
