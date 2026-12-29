package control

import (
	"context"
	"database/sql"
	"sync"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/mist"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
)

// A node that only read the media never gets an upload from its own report: that queues an index job.
// A node holding a previous version of the media gets neither.
func TestMediaIndexReportNeverGrantsWriteToReader(t *testing.T) {
	for _, tc := range []struct {
		name             string
		entitled, media  bool
		previous         bool
		stored, reported int64
		replaces         bool
		upload, job      bool
		invalidate       bool
	}{
		{name: "holds the media", entitled: true, media: true, stored: 2, reported: 9, upload: true},
		{name: "only read the media", entitled: true, stored: 2, reported: 9, job: true},
		{name: "unknown stored version", entitled: true, stored: -1, reported: 9, job: true},
		{name: "same version", entitled: true, media: true, stored: 9, reported: 9},
		{name: "older version", entitled: true, stored: 9, reported: 2},
		{name: "not entitled, holds the media", media: true, stored: 2, reported: 9},
		{name: "not entitled, only read the media", stored: 2, reported: 9},
		{name: "same version replacing a rejected index, holds the media", entitled: true, media: true, stored: 9, reported: 9, replaces: true, invalidate: true, upload: true},
		{name: "same version replacing a rejected index, only read the media", entitled: true, stored: 9, reported: 9, replaces: true, invalidate: true, job: true},
		{name: "older version replacing a rejected index", entitled: true, media: true, stored: 9, reported: 2, replaces: true},
		{name: "not entitled, replacing a rejected index", media: true, stored: 9, reported: 9, replaces: true},
		{name: "holds a previous version", entitled: true, previous: true, stored: 2, reported: 9},
		{name: "holds a previous version, replacing a rejected index", entitled: true, previous: true, stored: 9, reported: 9, replaces: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, _, _ := setupArtifactTestDeps(t)
			version := sql.NullInt64{Int64: tc.stored, Valid: tc.stored >= 0}
			mock.ExpectQuery("name: GetReportedMediaIndex").WithArgs(sqlmock.AnyArg(), sqlmock.AnyArg()).WillReturnRows(
				sqlmock.NewRows([]string{"tenant_id", "artifact_type", "media_key", "size_bytes", "format", "origin_cluster_id", "dtsh_synced", "dtsh_version", "node_has_media", "node_has_previous_version"}).
					AddRow("tenant-1", "vod", "vod/tenant-1/hash-1/hash-1.mkv.att-1", int64(2000), "mkv", "eu", true, version, tc.media, tc.previous))
			if tc.invalidate || tc.previous {
				mock.ExpectExec("name: InvalidateStoredMediaIndex").WithArgs("hash-1", "tenant-1").WillReturnResult(sqlmock.NewResult(0, 1))
			}
			sm := freshStateManager(t)
			freshClusterAccessCache(t)
			previousShared, previousRouting := platformSharedConfig.Load(), tenantStorageRoutingFn
			t.Cleanup(func() {
				platformSharedConfig.Store(previousShared)
				tenantStorageRoutingFn = previousRouting
			})
			platformSharedConfig.Store(&sync.Map{})
			AddPlatformSharedCluster("shared")
			tenantStorageRoutingFn = func(context.Context, string) (tenantStorageRouting, bool, error) {
				return tenantStorageRouting{}, true, nil
			}
			cluster := "foreign"
			if tc.entitled {
				cluster = "shared"
			}
			sm.SetNodeConnectionInfo(t.Context(), "node-1", "n", "", cluster, nil)

			uploads, jobs := 0, 0
			previous := triggerIndexSync
			triggerIndexSync = func(node, hash, kind, path string, v *int64, _ string) {
				if node != "node-1" || hash != "hash-1" || kind != "vod" || path != "/vod/hash-1.mkv" || v == nil || *v != tc.reported {
					t.Errorf("upload asked for %s %s %s %s %v", node, hash, kind, path, v)
				}
				uploads++
			}
			SetReportedMediaIndexHandler(func(_ context.Context, r ReportedMediaIndex) error {
				if want := (ReportedMediaIndex{NodeID: "node-1", TenantID: "tenant-1", ArtifactHash: "hash-1", ArtifactType: "vod", Format: "mkv", OriginClusterID: "eu", Version: tc.reported, ReplacesIndex: tc.replaces,
					MediaKey: "vod/tenant-1/hash-1/hash-1.mkv.att-1", MediaSizeBytes: 2000}); r != want {
					t.Errorf("job for %+v, want %+v", r, want)
				}
				jobs++
				return nil
			})
			t.Cleanup(func() { triggerIndexSync = previous; SetReportedMediaIndexHandler(nil) })

			processMediaIndexBuilt(&ipcpb.MediaIndexBuilt{AssetType: "clip", AssetHash: "hash-1", LocalPath: "/vod/hash-1.mkv", IndexVersion: tc.reported, ReplacesIndex: tc.replaces}, "node-1", logging.NewLogger())
			if (uploads == 1) != tc.upload || (jobs == 1) != tc.job || uploads+jobs > 1 {
				t.Fatalf("uploads = %d, jobs = %d; want upload %t, job %t", uploads, jobs, tc.upload, tc.job)
			}
			if err := mock.ExpectationsWereMet(); (err == nil) != (tc.invalidate || !tc.previous) {
				t.Fatalf("stored index invalidation (want %t): %v", tc.invalidate, err)
			}
		})
	}
}

// A completed index job's index is uploaded only when the media it was built
// from has the stored media's size. A node that reports another size indexed
// a previous version it still held.
func TestRebuiltIndexOfAnotherMediaSizeIsNotUploaded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		reported string
		upload   bool
	}{
		{name: "the stored media's size", reported: "2000", upload: true},
		{name: "no size reported", upload: true},
		{name: "a previous version's size", reported: "1000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, _, _ := setupArtifactTestDeps(t)
			mock.ExpectQuery("name: GetIndexJobArtifact").WillReturnRows(
				sqlmock.NewRows(indexJobArtifactColumns).AddRow("hash-1", "vod", int64(2000), int64(0), "media-k", "media-k"))
			uploads := 0
			previous := triggerIndexSync
			triggerIndexSync = func(string, string, string, string, *int64, string) { uploads++ }
			t.Cleanup(func() { triggerIndexSync = previous })
			outputs := map[string]string{mist.IndexJobVersionParam: "9", mist.IndexJobPathResult: "/vod/hash-1.mkv"}
			if tc.reported != "" {
				outputs[mist.IndexJobMediaSizeParam] = tc.reported
			}
			syncRebuiltIndex("job-1", "tenant-1", "node-1", outputs, logging.NewLogger())
			if got := uploads == 1; got != tc.upload {
				t.Fatalf("uploaded=%v, want %v", got, tc.upload)
			}
		})
	}
}

// An index whose tracks end far from the catalog's duration does not describe
// the stored media, whatever size the node reports for it.
func TestRebuiltIndexOfAnotherDurationIsNotUploaded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		catalog  int64
		reported string
		upload   bool
	}{
		{name: "tracks end at the catalog duration", catalog: 46800, reported: "46766", upload: true},
		{name: "no duration reported", catalog: 46800, upload: true},
		{name: "no catalog duration", reported: "12778", upload: true},
		{name: "tracks end at a previous version's duration", catalog: 46800, reported: "12778"},
		{name: "tracks end past the catalog duration", catalog: 12800, reported: "46766"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, _, _ := setupArtifactTestDeps(t)
			mock.ExpectQuery("name: GetIndexJobArtifact").WillReturnRows(
				sqlmock.NewRows(indexJobArtifactColumns).AddRow("hash-1", "vod", int64(2000), tc.catalog, "media-k", "media-k"))
			uploads := 0
			previous := triggerIndexSync
			triggerIndexSync = func(string, string, string, string, *int64, string) { uploads++ }
			t.Cleanup(func() { triggerIndexSync = previous })
			outputs := map[string]string{mist.IndexJobVersionParam: "9", mist.IndexJobPathResult: "/vod/hash-1.mkv", mist.IndexJobMediaSizeParam: "2000"}
			if tc.reported != "" {
				outputs[mist.IndexJobIndexDurationResult] = tc.reported
			}
			syncRebuiltIndex("job-1", "tenant-1", "node-1", outputs, logging.NewLogger())
			if got := uploads == 1; got != tc.upload {
				t.Fatalf("uploaded=%v, want %v", got, tc.upload)
			}
		})
	}
}

var indexJobArtifactColumns = []string{"artifact_hash", "artifact_type", "size_bytes", "duration_ms", "job_media_key", "media_key"}

// A completed index job's index is uploaded only for the media object the job
// was queued for, and only while that object is still the asset's media. A
// job that ran while the media was replaced read the previous version, and a
// job queued without a media object names nothing its index can be checked
// against.
func TestRebuiltIndexOfReplacedMediaIsNotUploaded(t *testing.T) {
	for _, tc := range []struct {
		name, jobKey, mediaKey, echoed string
		upload                         bool
	}{
		{name: "the media the job was queued for", jobKey: "vod/t/h/h.mkv.att-2", mediaKey: "vod/t/h/h.mkv.att-2", upload: true},
		{name: "the node indexed the job's media", jobKey: "vod/t/h/h.mkv.att-2", mediaKey: "vod/t/h/h.mkv.att-2", echoed: "vod/t/h/h.mkv.att-2", upload: true},
		{name: "media replaced while the job ran", jobKey: "vod/t/h/h.mkv.att-1", mediaKey: "vod/t/h/h.mkv.att-2"},
		{name: "a job queued without its media", mediaKey: "vod/t/h/h.mkv.att-2"},
		{name: "the node indexed another object", jobKey: "vod/t/h/h.mkv.att-2", mediaKey: "vod/t/h/h.mkv.att-2", echoed: "vod/t/h/h.mkv.att-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mock, _, _ := setupArtifactTestDeps(t)
			mock.ExpectQuery("name: GetIndexJobArtifact").WillReturnRows(
				sqlmock.NewRows(indexJobArtifactColumns).AddRow("hash-1", "vod", int64(2000), int64(46800), tc.jobKey, tc.mediaKey))
			var boundTo []string
			previous := triggerIndexSync
			triggerIndexSync = func(_, _, _, _ string, _ *int64, mediaKey string) { boundTo = append(boundTo, mediaKey) }
			t.Cleanup(func() { triggerIndexSync = previous })
			outputs := map[string]string{mist.IndexJobVersionParam: "9", mist.IndexJobPathResult: "/vod/hash-1.mkv",
				mist.IndexJobMediaSizeParam: "2000", mist.IndexJobIndexDurationResult: "46766"}
			if tc.echoed != "" {
				outputs[mist.IndexJobMediaKeyParam] = tc.echoed
			}
			syncRebuiltIndex("job-1", "tenant-1", "node-1", outputs, logging.NewLogger())
			if got := len(boundTo) == 1; got != tc.upload {
				t.Fatalf("uploaded=%v, want %v", got, tc.upload)
			}
			if tc.upload && boundTo[0] != tc.jobKey {
				t.Fatalf("upload bound to media %q, want the job's %q", boundTo[0], tc.jobKey)
			}
		})
	}
}
