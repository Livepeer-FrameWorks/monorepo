package jobs

import (
	"context"
	"database/sql"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/state"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	mediaauthoritypb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/media_authority"
)

// Foghorn decides about a clip's source node when it sends the job, and never
// uses a decision that was stored with it. A worker that cannot check
// addresses gets no job that only allows public ones.
func TestClipDispatchDecidesAboutItsSourceNode(t *testing.T) {
	const old, current = 15, 16
	for name, test := range map[string]struct {
		source   string
		owner    string
		protocol int32
		params   string
		sent     bool
		base     string
		allowed  string
	}{
		"same owner":                  {"source", "owner", current, "", true, "https://origin/view", "true"},
		"same owner, old worker":      {"source", "owner", old, "", true, "https://origin/view", "true"},
		"different owner":             {"source", "other", current, "", true, "https://origin/view", ""},
		"different owner, old worker": {"source", "other", old, "", false, "", ""},
		"unknown owner, old worker":   {"source", "", old, "", false, "", ""},
		"stored decision":             {"source", "other", current, `,"source_private_allowed":"true"`, true, "https://origin/view", ""},
		"unknown source node":         {"", "owner", current, "", true, "https://origin/view", ""},
		"worker is the source":        {"worker", "other", old, "", true, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			stream := &reconSendingStream{}
			t.Cleanup(control.SetupTestRegistry("worker", stream, test.protocol))
			sm := state.ResetDefaultManagerForTests()
			t.Cleanup(sm.Shutdown)
			seedProcessingNode(t, sm, "worker")
			sm.SetNodeConnectionInfo(t.Context(), "source", "", "", "source-cluster", nil)
			t.Cleanup(control.SetupTestRelayAddresses(func(string) *mediaauthoritypb.TenantAuthority {
				return &mediaauthoritypb.TenantAuthority{EffectiveClusterGrants: []*mediaauthoritypb.TenantClusterGrant{
					{ClusterId: "source-cluster", OwnerTenantId: test.owner, ClusterClass: "tenant_private"},
					{ClusterId: dispatchTestCluster, OwnerTenantId: "owner", ClusterClass: "tenant_private"},
				}}
			}, nil))
			db, mock, err := sqlmock.New()
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			mock.MatchExpectationsInOrder(false)
			for range 6 {
				mock.ExpectExec("UPDATE").WillReturnResult(sqlmock.NewResult(0, 1))
			}
			d := NewProcessingDispatcher(ProcessingDispatcherConfig{DB: db, Logger: logging.NewLogger()})
			d.dispatchJob(context.Background(), &processingJob{
				JobID: "job", TenantID: "tenant", JobType: "process", OriginCluster: dispatchTestCluster,
				ArtifactHash: sql.NullString{String: "clip", Valid: true}, ArtifactType: sql.NullString{String: "clip", Valid: true},
				SourceParams: sql.NullString{Valid: true, String: `{"source_kind":"chapter","source_stream_name":"vod+show",` +
					`"source_base_url":"https://origin/view","source_node_id":"` + test.source + `"` + test.params + `}`},
			})
			var params []map[string]string
			for _, message := range stream.messages() {
				if job := message.GetProcessingJobRequest(); job != nil {
					params = append(params, job.GetParams())
				}
			}
			if !test.sent {
				if len(params) != 0 {
					t.Fatalf("sent to a worker that cannot check addresses: %v", params)
				}
				return
			}
			if len(params) != 1 {
				t.Fatalf("sent %d jobs, want 1", len(params))
			}
			if got := params[0]["source_base_url"]; got != test.base {
				t.Errorf("source_base_url = %q, want %q", got, test.base)
			}
			if got := params[0]["source_private_allowed"]; got != test.allowed {
				t.Errorf("source_private_allowed = %q, want %q", got, test.allowed)
			}
		})
	}
}
