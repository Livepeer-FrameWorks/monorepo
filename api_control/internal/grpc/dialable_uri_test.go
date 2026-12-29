package grpc

import (
	"context"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
)

const (
	storedFullWidthHost = "rtmp://\uff42\uff4cocked\u3002example/live/Key\uff21"
	dialedFullWidthHost = "rtmp://blocked.example/live/Key\uff21"
	storedInvalidHost   = "rtmp://bad\u0378.example/live/key"
)

// The address an edge connects to must be the one the blocklist judged, also
// for a row stored before hosts were normalized. A host that has no valid form
// is left out without hiding the other targets.
func TestStoredTargetsLeaveCommodoreInTheFormThatIsChecked(t *testing.T) {
	rows := func(t *testing.T, encrypt func(string) (string, error)) *sqlmock.Rows {
		t.Helper()
		out := sqlmock.NewRows([]string{"id", "platform", "name", "target_uri", "video_choice"})
		for id, uri := range map[string]string{"wide": storedFullWidthHost, "invalid": storedInvalidHost} {
			stored, err := encrypt(uri)
			if err != nil {
				t.Fatal(err)
			}
			out.AddRow(id, "custom", id, stored, "AUTO")
		}
		return out
	}

	t.Run("target list", func(t *testing.T) {
		s, mock, enc, done := newPushTargetTestServer(t)
		defer done()
		mock.ExpectQuery("FROM commodore.push_targets").WithArgs(someStreamID, testTenantID).WillReturnRows(rows(t, enc.Encrypt))
		resp, err := s.GetStreamPushTargets(pushTargetServiceContext(), &commodorepb.GetStreamPushTargetsRequest{StreamId: someStreamID, TenantId: testTenantID})
		if err != nil {
			t.Fatal(err)
		}
		if got := resp.GetPushTargets(); len(got) != 1 || got[0].GetTargetUri() != dialedFullWidthHost || !resp.GetPushTargetsComplete() {
			t.Fatalf("targets = %+v complete = %v, want only %q", got, resp.GetPushTargetsComplete(), dialedFullWidthHost)
		}
	})

	t.Run("signed push targets", func(t *testing.T) {
		s, mock, pushKeys, _ := verificationSecretServer(t)
		s.logger = logging.NewLogger()
		mock.ExpectQuery("FROM commodore.push_targets").WithArgs(someStreamID, "tenant-1").WillReturnRows(rows(t, pushKeys.Encrypt))
		secret, err := s.compileLiveStreamSecret(context.Background(), "live:stream-1", someStreamID, "tenant-1", "push", false)
		if err != nil {
			t.Fatal(err)
		}
		if got := secret.GetPushTargets(); len(got) != 1 || got[0].GetTargetUri() != dialedFullWidthHost {
			t.Fatalf("targets = %+v, want only %q", got, dialedFullWidthHost)
		}
	})
}

func TestStoredPullSourceLeavesCommodoreInTheFormThatIsChecked(t *testing.T) {
	for _, tc := range []struct {
		name, stored, want string
		enabled            bool
	}{
		{"full-width host", storedFullWidthHost, dialedFullWidthHost, true},
		{"host without a valid form", storedInvalidHost, "", false},
		{"plain host is unchanged", "rtsp://User:Pw@Camera.example:554/Live", "rtsp://User:Pw@Camera.example:554/Live", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, mock, _, pullKeys := verificationSecretServer(t)
			s.logger = logging.NewLogger()
			stored, err := pullKeys.Encrypt(tc.stored)
			if err != nil {
				t.Fatal(err)
			}
			mock.ExpectQuery("FROM commodore.stream_pull_sources").WithArgs(someStreamID).
				WillReturnRows(sqlmock.NewRows([]string{"source_uri_enc", "enabled", "allowed_cluster_ids"}).AddRow(stored, true, "{cluster-a}"))
			mock.ExpectQuery("FROM commodore.push_targets").WithArgs(someStreamID, "tenant-1").
				WillReturnRows(sqlmock.NewRows([]string{"id", "platform", "name", "target_uri", "video_choice"}))
			secret, err := s.compileLiveStreamSecret(context.Background(), "live:stream-1", someStreamID, "tenant-1", "pull", false)
			if err != nil {
				t.Fatal(err)
			}
			if secret.GetSourceUri() != tc.want || secret.GetSourceEnabled() != tc.enabled {
				t.Fatalf("source = %q enabled %v, want %q enabled %v", secret.GetSourceUri(), secret.GetSourceEnabled(), tc.want, tc.enabled)
			}
		})
	}
}
