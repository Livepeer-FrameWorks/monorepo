package control

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// Mist's health lists a derived track with a "source" field; the recording selects
// audio=source and video=source, so only tracks without one hold media it records.
func TestDVRSourceMediaFromMistHealth(t *testing.T) {
	const stream = "live+abc"
	cases := []struct {
		name string
		body string
		want dvrSourceMedia
	}{
		{"source video and audio", `{"active_streams":{"live+abc":{"status":"Online","health":{
			"tracks":["H264 1920x1080","AAC 2ch"],
			"H264 1920x1080":{"codec":"H264","width":1920,"height":1080},
			"AAC 2ch":{"codec":"AAC","rate":48000,"channels":2}}}}}`, dvrSourceMediaPresent},
		{"source audio only", `{"active_streams":{"live+abc":{"status":"Online","health":{
			"tracks":["AAC 2ch"],"AAC 2ch":{"codec":"AAC","rate":48000,"channels":2}}}}}`, dvrSourceMediaPresent},
		// prod 2026-12-26: Mist erased the publisher's H264 and AAC after 50 s unfed; the RTMP
		// metadata track, the Livepeer renditions, the opus transcode and thumbnails stayed.
		{"publisher tracks erased, derived and metadata tracks left", `{"active_streams":{"live+abc":{"status":"Online","health":{
			"tracks":["H264 1280x720","opus 2ch","JSON meta","JPEG 320x180"],
			"H264 1280x720":{"codec":"H264","width":1280,"height":720,"source":"Invalid track 2"},
			"opus 2ch":{"codec":"opus","rate":48000,"channels":2,"source":"Invalid track 1"},
			"JSON meta":{"codec":"JSON"},
			"JPEG 320x180":{"codec":"JPEG","width":320,"height":180}}}}}`, dvrSourceMediaPaused},
		// A transcode backlog keeps writing renditions after the publisher stopped: the buffer
		// stays online on derived tracks alone, without a metadata track.
		{"only derived renditions still written", `{"active_streams":{"live+abc":{"status":"Online","health":{
			"tracks":["H264 1280x720","H264 640x360","opus 2ch"],
			"H264 1280x720":{"codec":"H264","width":1280,"height":720,"source":"Invalid track 2"},
			"H264 640x360":{"codec":"H264","width":640,"height":360,"source":"Invalid track 2"},
			"opus 2ch":{"codec":"opus","rate":48000,"channels":2,"source":"Invalid track 1"}}}}}`, dvrSourceMediaPaused},
		{"online buffer without tracks", `{"active_streams":{"live+abc":{"status":"Online","health":{"tracks":null,"jitter":0}}}}`, dvrSourceMediaPaused},
		{"online buffer without health", `{"active_streams":{"live+abc":{"status":"Online"}}}`, dvrSourceMediaUnknown},
		{"buffer shutting down", `{"active_streams":{"live+abc":{"status":"Shutting down","health":{"tracks":null}}}}`, dvrSourceMediaEnded},
		{"buffer offline", `{"active_streams":{"live+abc":{"status":"Offline"}}}`, dvrSourceMediaEnded},
		{"stream not active", `{"active_streams":null}`, dvrSourceMediaEnded},
		{"stream not listed", `{"active_streams":{"live+other":{"status":"Online"}}}`, dvrSourceMediaEnded},
		{"buffer waiting for data", `{"active_streams":{"live+abc":{"status":"Waiting for data","health":{"tracks":null}}}}`, dvrSourceMediaUnknown},
		{"buffer initializing", `{"active_streams":{"live+abc":{"status":"Initializing"}}}`, dvrSourceMediaUnknown},
		{"buffer booting", `{"active_streams":{"live+abc":{"status":"Booting"}}}`, dvrSourceMediaUnknown},
		{"answer without the stream list", `{}`, dvrSourceMediaUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reader := &fakeActiveStreams{body: tc.body}
			if got := mistDVRSourceMedia(reader)(stream); got != tc.want {
				t.Fatalf("source media = %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("API call fails", func(t *testing.T) {
		if got := mistDVRSourceMedia(&fakeActiveStreams{err: errors.New("timeout")})(stream); got != dvrSourceMediaUnknown {
			t.Fatalf("source media = %v, want unknown", got)
		}
	})
}

// pausedPublisherDVR is a recording that wrote segments and whose writer is gone from
// Mist's push list, with the source media the test sets.
func pausedPublisherDVR(t *testing.T, media *dvrSourceMedia) (*DVRManager, *erroredPushFakeMist, *DVRJob, *[]*ipcpb.DVRStopped) {
	t.Helper()
	const dvrHash = "hash-publisher-pause"
	target := "/data/dvr/s/" + dvrHash + "/segments/$c.ts?m3u8=../" + dvrHash + ".m3u8&append=1"
	mc := &erroredPushFakeMist{}
	var stops []*ipcpb.DVRStopped
	job := &DVRJob{
		DVRHash: dvrHash, InternalName: "x", StreamName: "live+x", TargetURI: target, PushID: 7,
		Config: &ipcpb.DVRConfig{}, Status: "recording", MaxRetries: MaxDVRRetries, SegmentCount: 146,
		Logger: logging.NewLogger(), SyncedSegments: make(map[string]bool),
		SendFunc: func(m *ipcpb.ControlMessage) {
			if s := m.GetDvrStopped(); s != nil {
				stops = append(stops, s)
			}
		},
	}
	dm := &DVRManager{
		logger: logging.NewLogger(), jobs: map[string]*DVRJob{dvrHash: job}, mistClient: mc,
		sourceMedia: func(string) dvrSourceMedia { return *media },
		sourceState: func(string) ipcpb.DVRSourceState { return sourceStateOf(*media) },
	}
	return dm, mc, job, &stops
}

// prod 2026-12-23..27: an RTMP publisher stopped sending while its connection stayed open.
// Mist erased its tracks after 50 s and ended the recording's writer, while the buffer
// stayed online on the RTMP metadata track. Helmsman reported the recording stopped with a
// live source, Foghorn recorded the session afresh on a source with no media, and that
// recording failed with no playable segments once the connection closed. The recording
// instead waits for the publisher: it stays open without a writer and without a report.
func TestMaintainPushStatus_PublisherPauseKeepsRecordingOpen(t *testing.T) {
	media := dvrSourceMediaPaused
	dm, mc, job, stops := pausedPublisherDVR(t, &media)

	for range 3 {
		dm.maintainPushStatus(job)
	}

	if len(*stops) != 0 {
		t.Fatalf("a paused publisher ended the recording: %d stop reports, first %v", len(*stops), (*stops)[0])
	}
	if dm.jobs[job.DVRHash] != job {
		t.Fatal("a paused publisher removed the recording's job")
	}
	if mc.startCalls != 0 {
		t.Fatalf("a writer was started on a source without media: %d PushStart calls", mc.startCalls)
	}
}

// prod 2026-12-26: the Livepeer renditions of a stopped publisher were still being written
// from the transcode backlog, which kept the buffer online until Mist erased the publisher's
// H264 and AAC. The decision reads Mist's own report here: a buffer online on derived tracks
// alone holds the recording like one online on its metadata track.
func TestMaintainPushStatus_TranscodeBacklogKeepsRecordingOpen(t *testing.T) {
	media := dvrSourceMediaPaused
	dm, mc, job, stops := pausedPublisherDVR(t, &media)
	reader := &fakeActiveStreams{body: `{"active_streams":{"live+x":{"status":"Online","health":{
		"tracks":["H264 1280x720","H264 640x360","opus 2ch"],
		"H264 1280x720":{"codec":"H264","width":1280,"height":720,"source":"Invalid track 2"},
		"H264 640x360":{"codec":"H264","width":640,"height":360,"source":"Invalid track 2"},
		"opus 2ch":{"codec":"opus","rate":48000,"channels":2,"source":"Invalid track 1"}}}}}`}
	dm.sourceMedia = mistDVRSourceMedia(reader)
	dm.sourceState = mistDVRSourceState(reader)

	for range 3 {
		dm.maintainPushStatus(job)
	}

	if len(*stops) != 0 {
		t.Fatalf("a buffer online on derived renditions ended the recording: %d stop reports, first %v", len(*stops), (*stops)[0])
	}
	if dm.jobs[job.DVRHash] != job || mc.startCalls != 0 {
		t.Fatalf("job kept=%v, PushStart calls %d; want the job held and no writer", dm.jobs[job.DVRHash] == job, mc.startCalls)
	}
}

// movingActiveStreams answers each read with the next body and repeats the last one.
type movingActiveStreams struct {
	bodies []string
	fakeActiveStreams
}

func (m *movingActiveStreams) GetActiveStreamsFilteredContext(ctx context.Context, streams []string) (map[string]any, error) {
	m.body = m.bodies[min(m.called, len(m.bodies)-1)]
	return m.fakeActiveStreams.GetActiveStreamsFilteredContext(ctx, streams)
}

func sourceTracksAt(lastMs string) string {
	return `{"active_streams":{"live+x":{"status":"Online","lastms":` + lastMs + `,"health":{
		"tracks":["H264 1920x1080","AAC 2ch"],
		"H264 1920x1080":{"codec":"H264","width":1920,"height":1080},
		"AAC 2ch":{"codec":"AAC","rate":48000,"channels":2}}}}}`
}

// A stalled publisher's tracks stay listed for as long as other writers hold the buffer, while a
// reader gives up on them sooner. Tracks whose position stands still are no media.
func TestDVRSourceMediaNeedsAMovingSource(t *testing.T) {
	shortenSourceMovementWait(t)
	const gone = `{"active_streams":null}`
	for _, tc := range []struct {
		name   string
		bodies []string
		want   dvrSourceMedia
	}{
		{"position moves", []string{sourceTracksAt("9000"), sourceTracksAt("9033")}, dvrSourceMediaPresent},
		{"position stands still", []string{sourceTracksAt("9000")}, dvrSourceMediaPaused},
		{"position restarts", []string{sourceTracksAt("9000"), sourceTracksAt("40")}, dvrSourceMediaPresent},
		{"position unreadable", []string{sourceTracksAt("null")}, dvrSourceMediaPresent},
		{"source ends between the reads", []string{sourceTracksAt("9000"), gone}, dvrSourceMediaEnded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := mistDVRSourceMedia(&movingActiveStreams{bodies: tc.bodies})("live+x"); got != tc.want {
				t.Fatalf("source media = %v, want %v", got, tc.want)
			}
		})
	}
}

// The writer ends before Mist erases the stalled publisher's tracks. Completing the recording there
// makes Foghorn start one on a source that sends nothing, which ends nearly empty.
func TestMaintainPushStatus_StalledPublisherWithTracksKeepsRecordingOpen(t *testing.T) {
	shortenSourceMovementWait(t)
	media := dvrSourceMediaPresent
	dm, mc, job, stops := pausedPublisherDVR(t, &media)
	read := func(bodies ...string) {
		reader := &movingActiveStreams{bodies: bodies}
		dm.sourceMedia, dm.sourceState = mistDVRSourceMedia(reader), mistDVRSourceState(reader)
	}
	read(sourceTracksAt("9000"))
	for range 3 {
		dm.maintainPushStatus(job)
	}
	if len(*stops) != 0 || dm.jobs[job.DVRHash] != job || mc.startCalls != 0 {
		t.Fatalf("%d stop reports, job kept %v, %d writers; want the recording held without a writer", len(*stops), dm.jobs[job.DVRHash] == job, mc.startCalls)
	}

	read(sourceTracksAt("9000"), sourceTracksAt("9033"))
	dm.maintainPushStatus(job)
	if len(*stops) != 0 || mc.startCalls != 1 {
		t.Fatalf("%d stop reports, %d writers; want the same recording on one new writer once the publisher sends again", len(*stops), mc.startCalls)
	}
}

func shortenSourceMovementWait(t *testing.T) {
	t.Helper()
	previous := dvrSourceMovementWait
	dvrSourceMovementWait = time.Millisecond
	t.Cleanup(func() { dvrSourceMovementWait = previous })
}

// When the publisher feeds the source again, the same recording resumes on a new writer
// with the same target, which appends to the recording's playlist.
func TestMaintainPushStatus_PublisherResumeContinuesRecording(t *testing.T) {
	media := dvrSourceMediaPaused
	dm, mc, job, stops := pausedPublisherDVR(t, &media)
	job.RetryCount = MaxDVRRetries
	dm.maintainPushStatus(job)

	media = dvrSourceMediaPresent
	dm.maintainPushStatus(job)

	if len(*stops) != 0 {
		t.Fatalf("the resumed recording was reported stopped: %v", (*stops)[0])
	}
	if mc.startCalls != 1 || len(mc.pushes) != 1 || mc.pushes[0].TargetURI != job.TargetURI {
		t.Fatalf("want one new writer on the recording's target, got %d starts, pushes %+v", mc.startCalls, mc.pushes)
	}
	if dm.jobs[job.DVRHash] != job || job.PushID != mc.pushes[0].ID {
		t.Fatalf("the recording does not follow the new writer: push id %d, pushes %+v", job.PushID, mc.pushes)
	}
}

// When the source ends while the recording waits, the recording ends as a recording whose
// source ended, with the segments it holds.
func TestMaintainPushStatus_SourceEndWhilePausedCompletesRecording(t *testing.T) {
	media := dvrSourceMediaPaused
	dm, mc, job, stops := pausedPublisherDVR(t, &media)
	dm.maintainPushStatus(job)

	media = dvrSourceMediaEnded
	dm.maintainPushStatus(job)

	if len(*stops) != 1 || (*stops)[0].GetStatus() != "success" || (*stops)[0].GetSourceState() != ipcpb.DVRSourceState_DVR_SOURCE_STATE_ENDED {
		t.Fatalf("want one success report with an ended source, got %v", *stops)
	}
	if _, kept := dm.jobs[job.DVRHash]; kept || mc.startCalls != 0 {
		t.Fatalf("job kept=%v, PushStart calls %d; want the job removed and no writer", kept, mc.startCalls)
	}
}

// A recording waiting for its publisher ends only on Mist's definite report that its source ended.
// A failed or timed-out API call, or a buffer still initializing, booting or waiting for data, says
// nothing about the source, and ending the recording on it loses the media the publisher sends when
// it resumes.
func TestMaintainPushStatus_HeldRecordingWaitsThroughUnclearSourceState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reader *fakeActiveStreams
	}{
		{"API call fails", &fakeActiveStreams{err: errors.New("context deadline exceeded")}},
		{"buffer initializing", &fakeActiveStreams{body: `{"active_streams":{"live+x":{"status":"Initializing"}}}`}},
		{"buffer waiting for data", &fakeActiveStreams{body: `{"active_streams":{"live+x":{"status":"Waiting for data","health":{"tracks":null}}}}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			media := dvrSourceMediaPaused
			dm, mc, job, stops := pausedPublisherDVR(t, &media)
			dm.maintainPushStatus(job)
			if !job.awaitingPublisher {
				t.Fatal("the paused recording is not held")
			}

			dm.sourceMedia = mistDVRSourceMedia(tc.reader)
			dm.sourceState = mistDVRSourceState(tc.reader)
			for range 3 {
				dm.maintainPushStatus(job)
			}
			if len(*stops) != 0 || dm.jobs[job.DVRHash] != job || mc.startCalls != 0 {
				t.Fatalf("%d stop reports, job kept %v, %d writers; want the recording still held", len(*stops), dm.jobs[job.DVRHash] == job, mc.startCalls)
			}

			ended := &fakeActiveStreams{body: `{"active_streams":null}`}
			dm.sourceMedia = mistDVRSourceMedia(ended)
			dm.sourceState = mistDVRSourceState(ended)
			dm.maintainPushStatus(job)
			if len(*stops) != 1 || (*stops)[0].GetStatus() != "success" {
				t.Fatalf("source ended: reports %v, want one success report", *stops)
			}
		})
	}
}

// A writer lost while the source still has media ends the recording as before: Foghorn
// records the live session afresh.
func TestMaintainPushStatus_WriterLostWithMediaStillCompletes(t *testing.T) {
	media := dvrSourceMediaPresent
	dm, mc, job, stops := pausedPublisherDVR(t, &media)

	dm.maintainPushStatus(job)

	if len(*stops) != 1 || (*stops)[0].GetSourceState() != ipcpb.DVRSourceState_DVR_SOURCE_STATE_LIVE || mc.startCalls != 0 {
		t.Fatalf("want one report with a live source and no new writer, got %v and %d starts", *stops, mc.startCalls)
	}
}

// A recording without segments whose source has no media yet does not spend its writer
// retries on it: the 2026-12-26 recording started 7 writers that each aborted with
// "Stream not available for recording".
func TestMaintainPushStatus_NoWriterRetriesWithoutSourceMedia(t *testing.T) {
	media := dvrSourceMediaPaused
	dm, mc, job, stops := pausedPublisherDVR(t, &media)
	job.SegmentCount = 0

	for range 3 {
		dm.maintainPushStatus(job)
	}

	if mc.startCalls != 0 || job.RetryCount != 0 || len(*stops) != 0 {
		t.Fatalf("PushStart calls %d, retries %d, stop reports %d; want none while the source has no media",
			mc.startCalls, job.RetryCount, len(*stops))
	}

	media = dvrSourceMediaPresent
	dm.maintainPushStatus(job)
	if mc.startCalls != 1 {
		t.Fatalf("PushStart calls %d once the source has media, want 1", mc.startCalls)
	}
}

// A held recording's media ends where its writer ended, not when its source does:
// Foghorn bounds the recording at the stop report's end time, and a recording whose
// range runs minutes past its last media lists a stretch it holds nothing for.
func TestMaintainPushStatus_SourceEndWhilePausedReportsWriterEnd(t *testing.T) {
	media := dvrSourceMediaPaused
	dm, _, job, stops := pausedPublisherDVR(t, &media)
	clock := time.Unix(1798000000, 0)
	dm.nowFn = func() time.Time { return clock }
	writerEnd := clock
	dm.maintainPushStatus(job)

	clock = clock.Add(3 * time.Minute)
	dm.maintainPushStatus(job)
	media = dvrSourceMediaEnded
	dm.maintainPushStatus(job)

	if len(*stops) != 1 || (*stops)[0].GetEndedAt() != writerEnd.Unix() {
		t.Fatalf("want one report ending at the writer end %d, got %v", writerEnd.Unix(), *stops)
	}
}

// A recording that resumed after a pause has media up to its end again, so its
// report ends when it is sent; so does one whose writer ended while the source
// still had media.
func TestMaintainPushStatus_RecordingWithMediaReportsItsStopTime(t *testing.T) {
	for _, resumed := range []bool{true, false} {
		media := dvrSourceMediaPaused
		if !resumed {
			media = dvrSourceMediaPresent
		}
		dm, mc, job, stops := pausedPublisherDVR(t, &media)
		clock := time.Unix(1798000000, 0)
		dm.nowFn = func() time.Time { return clock }
		if resumed {
			dm.maintainPushStatus(job)
			clock = clock.Add(time.Minute)
			media = dvrSourceMediaPresent
			dm.maintainPushStatus(job)
			if mc.startCalls != 1 {
				t.Fatalf("the paused recording did not resume: %d PushStart calls", mc.startCalls)
			}
			mc.pushes = nil
		}
		clock = clock.Add(2 * time.Minute)
		dm.maintainPushStatus(job)

		if len(*stops) != 1 || (*stops)[0].GetEndedAt() != clock.Unix() {
			t.Fatalf("resumed=%v: want one report ending at %d, got %v", resumed, clock.Unix(), *stops)
		}
	}
}

// sourceStateOf is the stop report's source state a test's source media stands for.
func sourceStateOf(media dvrSourceMedia) ipcpb.DVRSourceState {
	switch media {
	case dvrSourceMediaEnded:
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_ENDED
	case dvrSourceMediaUnknown:
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_UNSPECIFIED
	default:
		return ipcpb.DVRSourceState_DVR_SOURCE_STATE_LIVE
	}
}

// A held recording does not wait forever on an answer that never resolves (Mist's API stays down, or
// the buffer hangs initializing) when the source's end was missed: Mist's answer that does not say
// for dvrHeldUnknownSourceLimit without a break ends the recording. A few unclear answers do not, and
// a clear answer in between starts the bound again.
func TestMaintainPushStatus_HeldRecordingEndsAfterUnclearSourceStateForTheBound(t *testing.T) {
	step := dvrHeldUnknownSourceLimit / 4
	for _, tc := range []struct {
		name  string
		media []dvrSourceMedia
		ends  bool
	}{
		{"unclear for less than the bound", []dvrSourceMedia{dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaUnknown}, false},
		{"unclear past the bound", []dvrSourceMedia{dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaUnknown}, true},
		{"a clear answer starts the bound again", []dvrSourceMedia{dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaPaused, dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaUnknown, dvrSourceMediaUnknown}, false},
		// The normal answer during a pause is Paused: single unclear answers far apart are not a
		// stretch of unclear answers.
		{"single unclear answers 20 minutes apart with Paused between", []dvrSourceMedia{dvrSourceMediaUnknown, dvrSourceMediaPaused, dvrSourceMediaPaused, dvrSourceMediaPaused, dvrSourceMediaPaused, dvrSourceMediaPaused, dvrSourceMediaPaused, dvrSourceMediaPaused, dvrSourceMediaUnknown}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			media := dvrSourceMediaPaused
			dm, mc, job, stops := pausedPublisherDVR(t, &media)
			clock := time.Unix(1798000000, 0)
			dm.nowFn = func() time.Time { return clock }
			dm.maintainPushStatus(job)
			for _, m := range tc.media {
				clock = clock.Add(step)
				media = m
				dm.maintainPushStatus(job)
			}
			if tc.ends {
				if len(*stops) != 1 || (*stops)[0].GetStatus() != "success" || dm.jobs[job.DVRHash] != nil || mc.startCalls != 0 {
					t.Fatalf("reports %v, job kept %v, %d writers; want one success report and no job", *stops, dm.jobs[job.DVRHash] != nil, mc.startCalls)
				}
				return
			}
			if len(*stops) != 0 || dm.jobs[job.DVRHash] != job || !job.awaitingPublisher {
				t.Fatalf("%d reports, job kept %v; want the recording still held", len(*stops), dm.jobs[job.DVRHash] == job)
			}
		})
	}
}

// A writer running again ends a stretch of unclear answers: a later pause starts its bound afresh
// instead of from an unclear answer before the writer came back.
func TestMaintainPushStatus_RunningWriterEndsAStretchOfUnclearSourceState(t *testing.T) {
	media := dvrSourceMediaPaused
	dm, mc, job, stops := pausedPublisherDVR(t, &media)
	clock := time.Unix(1798000000, 0)
	dm.nowFn = func() time.Time { return clock }
	dm.maintainPushStatus(job)

	media = dvrSourceMediaUnknown
	dm.maintainPushStatus(job)

	clock = clock.Add(dvrHeldUnknownSourceLimit / 4)
	mc.pushes = []mist.PushInfo{{ID: job.PushID, StreamName: job.StreamName, TargetURI: job.TargetURI}}
	dm.maintainPushStatus(job)

	clock = clock.Add(2 * dvrHeldUnknownSourceLimit)
	mc.pushes = nil
	dm.maintainPushStatus(job)
	if len(*stops) != 0 || dm.jobs[job.DVRHash] != job {
		t.Fatalf("%d reports, job kept %v; want the recording still held after one unclear answer", len(*stops), dm.jobs[job.DVRHash] == job)
	}
}
