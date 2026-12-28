//go:build schema_verify

package grpc

import (
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// A cell learns until when to keep an asset, also when the asset's catalog entry
// went with its deletion, and learns nothing when the choice cannot be read.
func TestMediaRetentionAnswers_RealPG(t *testing.T) {
	const day = 24 * time.Hour
	ended := time.Now().Add(-31 * day).UTC().Truncate(time.Second)
	at := func(days int) *timestamppb.Timestamp { return timestamppb.New(ended.Add(time.Duration(days) * day)) }
	down := status.Error(codes.Unavailable, "down")
	for name, tc := range map[string]struct {
		kind, recording string
		registered      string // kind of the catalog row, if there is one
		set             string
		dvr, stream     any
		plan            int32
		billing         error
		until           *timestamppb.Timestamp
		noAnchor        bool
		known           bool
		want            *timestamppb.Timestamp
	}{
		"deleted recording, account keeps":         {kind: "dvr", dvr: 0, until: at(30), known: true},
		"deleted recording, stream keeps":          {kind: "dvr", dvr: 7, stream: 0, until: at(30), known: true},
		"deleted recording, ninety days":           {kind: "dvr", dvr: 90, until: at(30), known: true, want: at(90)},
		"deleted recording, thirty days chosen":    {kind: "dvr", dvr: 30, until: at(30), known: true, want: at(30)},
		"deleted recording, no choice, no billing": {kind: "dvr", billing: down, until: at(30), known: true, want: at(30)},
		"deleted recording, plan of thirty days":   {kind: "dvr", dvr: 0, plan: 30, until: at(30), known: true, want: at(30)},
		"deleted recording, plan unknown":          {kind: "dvr", dvr: 0, billing: down, until: at(30)},
		"deleted recording with its own date":      {kind: "dvr", dvr: 0, until: at(12), known: true, want: at(12)},
		"deleted chapter, account keeps":           {kind: "chapter", recording: "asset", dvr: 0, until: at(30), known: true},
		"deleted chapter without a recording":      {kind: "chapter", dvr: 0, until: at(30), noAnchor: true},
		"deleted upload of thirty days":            {kind: "vod", until: at(30), known: true},
		"recording that recorded its choice":       {kind: "dvr", registered: "dvr", set: "retention_choice_days = 30", dvr: 0, until: at(30), known: true, want: at(30)},
		"recording that recorded keep":             {kind: "dvr", registered: "dvr", set: "retention_choice_days = 0", dvr: 7, until: at(30), known: true},
		"chapter of a recording that keeps":        {kind: "chapter", recording: "asset", registered: "dvr", set: "retention_choice_days = 0", until: at(30), known: true},
		"recording with a customer's date":         {kind: "dvr", registered: "dvr", set: "retention_source = 'per_asset_override', retention_override_until = '" + ended.Add(12*day).Format(time.DateTime) + "'", dvr: 0, until: at(12), known: true, want: at(12)},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRetentionFixture(t)
			f.planCap, f.billing = tc.plan, tc.billing
			if tc.dvr != nil {
				f.accountPolicy("default_dvr_retention_days", tc.dvr.(int), time.Hour)
			}
			f.exec(`UPDATE commodore.streams SET dvr_retention_days_override = $1`, tc.stream)
			if tc.registered != "" {
				f.asset(tc.registered, "asset", "cell-a", ended, tc.until.AsTime(), tc.set)
			}
			question := &commodorepb.MediaRetentionQuestion{
				ArtifactHash: "asset", ArtifactType: tc.kind, RecordingHash: tc.recording, StreamInternalName: "live+retention",
				AnchorAt: timestamppb.New(ended), RetentionUntil: tc.until,
			}
			if tc.noAnchor {
				question.AnchorAt = nil
			}
			resp, err := f.s.ResolveMediaRetention(serviceCtx(), &commodorepb.ResolveMediaRetentionRequest{TenantId: retentionTenant, Assets: []*commodorepb.MediaRetentionQuestion{question}})
			if err != nil || len(resp.GetAnswers()) != 1 {
				t.Fatalf("answers %v, %v", resp, err)
			}
			got := resp.GetAnswers()[0]
			if got.GetArtifactHash() != "asset" || got.GetKnown() != tc.known || (got.GetRetentionUntil() == nil) != (tc.want == nil) ||
				(tc.want != nil && !got.GetRetentionUntil().AsTime().Equal(tc.want.AsTime())) {
				t.Fatalf("answer %v, want known=%t until %v", got, tc.known, tc.want)
			}
		})
	}
	f := newRetentionFixture(t)
	if _, err := f.s.ResolveMediaRetention(ctxAs(retentionUser, retentionTenant, "owner"), &commodorepb.ResolveMediaRetentionRequest{TenantId: retentionTenant}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("a customer session was answered: %v", err)
	}
}
