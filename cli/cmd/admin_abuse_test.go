package cmd

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	periscopepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/periscope"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
)

type fakeTenantBlocker struct {
	request *commodorepb.AdminBlockTenantIdentifiersRequest
}

func (f *fakeTenantBlocker) AdminBlockTenantIdentifiers(_ context.Context, request *commodorepb.AdminBlockTenantIdentifiersRequest) (*commodorepb.AdminBlockTenantIdentifiersResponse, error) {
	f.request = request
	added := []*commodorepb.BlocklistEntry{{Id: "e1", EntryType: "wallet_address", Value: "0xAbC", CreatedBy: "op", Reason: request.GetReason()}}
	for i, address := range request.GetPublisherAddresses() {
		added = append(added, &commodorepb.BlocklistEntry{Id: "p" + string(rune('0'+i)), EntryType: "publisher_cidr", Value: address + "/32", CreatedBy: "op", Reason: request.GetReason()})
	}
	return &commodorepb.AdminBlockTenantIdentifiersResponse{Added: added, Skipped: []string{`publisher_cidr "bogus": invalid`}}, nil
}

type fakeCardFingerprints struct {
	request *purserpb.AdminListTenantCardFingerprintsRequest
	values  []string
	err     error
}

func (f *fakeCardFingerprints) AdminListTenantCardFingerprints(_ context.Context, request *purserpb.AdminListTenantCardFingerprintsRequest) (*purserpb.AdminListTenantCardFingerprintsResponse, error) {
	f.request = request
	return &purserpb.AdminListTenantCardFingerprintsResponse{CardFingerprints: f.values}, f.err
}

type fakeIngestSessions struct {
	request *periscopepb.ListTenantIngestSessionsRequest
	starts  []*periscopepb.TenantIngestStart
	status  map[string]*periscopepb.StreamStatusResponse
}

func (f *fakeIngestSessions) ListTenantIngestSessions(_ context.Context, request *periscopepb.ListTenantIngestSessionsRequest) (*periscopepb.ListTenantIngestSessionsResponse, error) {
	f.request = request
	return &periscopepb.ListTenantIngestSessionsResponse{Starts: f.starts}, nil
}

func (f *fakeIngestSessions) GetStreamsStatus(context.Context, string, []string) (*periscopepb.StreamsStatusResponse, error) {
	return &periscopepb.StreamsStatusResponse{Statuses: f.status}, nil
}

// suspend --block sends the tenant's distinct publisher addresses of the last
// 30 days to Commodore and prints every entry it added.
func TestTenantBlockIdentifiersSendsPublisherAddressesAndPrintsEntries(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	sessions := &fakeIngestSessions{starts: []*periscopepb.TenantIngestStart{
		{SourceAddress: "203.0.113.9"}, {SourceAddress: "198.51.100.4"}, {SourceAddress: "203.0.113.9"}, {SourceAddress: ""},
	}}
	blocker := &fakeTenantBlocker{}
	cards := &fakeCardFingerprints{values: []string{"fp_card1", "fp_card2"}}
	var out bytes.Buffer
	if err := runTenantBlockIdentifiers(context.Background(), &out, blocker, sessions, cards, "jwt", "tenant-1", "piracy", now, false); err != nil {
		t.Fatal(err)
	}
	if cards.request.GetTenantId() != "tenant-1" || strings.Join(blocker.request.GetCardFingerprints(), ",") != "fp_card1,fp_card2" {
		t.Fatalf("card fingerprints = %v (asked %v)", blocker.request.GetCardFingerprints(), cards.request)
	}
	if got := sessions.request.GetSince().AsTime(); !got.Equal(now.Add(-30 * 24 * time.Hour)) {
		t.Fatalf("since = %s, want 30 days back", got)
	}
	if got := strings.Join(blocker.request.GetPublisherAddresses(), ","); got != "198.51.100.4,203.0.113.9" {
		t.Fatalf("publisher addresses = %q", got)
	}
	if blocker.request.GetTenantId() != "tenant-1" || blocker.request.GetReason() != "piracy" {
		t.Fatalf("request = %+v", blocker.request)
	}
	for _, want := range []string{"Added 3 blocklist entries", "wallet_address", "203.0.113.9/32", "198.51.100.4/32", `Skipped publisher_cidr "bogus"`} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("output lacks %q:\n%s", want, out.String())
		}
	}
}

// suspend --block blocks nothing when Purser cannot list the tenant's card
// fingerprints, so no card that verified the tenant is silently left open.
func TestTenantBlockIdentifiersFailsWithoutCardFingerprints(t *testing.T) {
	blocker := &fakeTenantBlocker{}
	cards := &fakeCardFingerprints{err: errors.New("purser unavailable")}
	err := runTenantBlockIdentifiers(context.Background(), &bytes.Buffer{}, blocker, &fakeIngestSessions{}, cards, "jwt", "tenant-1", "piracy", time.Now(), false)
	if err == nil || blocker.request != nil {
		t.Fatalf("err = %v, request = %v; want a failure before blocking", err, blocker.request)
	}
}

type fakeStreamModerator struct {
	calls []string
}

func (f *fakeStreamModerator) respond(action string, request *commodorepb.AdminStreamModerationRequest) *commodorepb.AdminStreamModerationResponse {
	f.calls = append(f.calls, action+":"+request.GetStream()+":"+request.GetReason())
	return &commodorepb.AdminStreamModerationResponse{StreamId: "s1", TenantId: "t1", PlaybackId: "pb", Blocked: action == "block", Changed: true, IngestStopRequested: action != "unblock"}
}

func (f *fakeStreamModerator) AdminStopStream(_ context.Context, r *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error) {
	return f.respond("stop", r), nil
}

func (f *fakeStreamModerator) AdminBlockStream(_ context.Context, r *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error) {
	return f.respond("block", r), nil
}

func (f *fakeStreamModerator) AdminUnblockStream(_ context.Context, r *commodorepb.AdminStreamModerationRequest) (*commodorepb.AdminStreamModerationResponse, error) {
	return f.respond("unblock", r), nil
}

func TestStreamModerationCallsTheMatchingRPC(t *testing.T) {
	moderator := &fakeStreamModerator{}
	for _, action := range []string{"stop", "block", "unblock"} {
		var out bytes.Buffer
		if err := runStreamModeration(context.Background(), &out, moderator, "jwt", action, " pb ", "piracy", false); err != nil {
			t.Fatal(err)
		}
		if action != "unblock" && !strings.Contains(out.String(), "Disconnect queued") {
			t.Fatalf("%s output lacks the disconnect: %s", action, out.String())
		}
	}
	if got := strings.Join(moderator.calls, ","); got != "stop:pb:piracy,block:pb:piracy,unblock:pb:piracy" {
		t.Fatalf("calls = %s", got)
	}
	if err := runStreamModeration(context.Background(), &bytes.Buffer{}, moderator, "", "stop", "pb", "x", false); err == nil {
		t.Fatal("moderation without an operator session ran")
	}
}

func TestBlocklistAddRequestNormalizesAndValidates(t *testing.T) {
	now := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	request, err := blocklistAddRequest("publisher_cidr", "203.0.113.77/24", "piracy", "30d", "", now)
	if err != nil {
		t.Fatal(err)
	}
	if request.GetValue() != "203.0.113.0/24" || !request.GetExpiresAt().AsTime().Equal(now.Add(30*24*time.Hour)) {
		t.Fatalf("request = %+v", request)
	}
	for _, bad := range [][3]string{{"nope", "x", "r"}, {"email", "not-an-email", "r"}, {"email", "a@b.example", ""}} {
		if _, err := blocklistAddRequest(bad[0], bad[1], bad[2], "", "", now); err == nil {
			t.Fatalf("blocklistAddRequest(%v) accepted", bad)
		}
	}
}

type fakeStreamInspector struct{}

func (fakeStreamInspector) AdminInspectStream(context.Context, *commodorepb.AdminInspectStreamRequest) (*commodorepb.AdminInspectStreamResponse, error) {
	return &commodorepb.AdminInspectStreamResponse{
		StreamId: "s1", TenantId: "t1", PlaybackId: "pb", Blocked: true, BlockReason: "piracy", BlockedBy: "op",
		PosterUrl: "https://chandler.example/assets/s1/poster.jpg?operator_view=1.ab",
	}, nil
}

func TestStreamInspectShowsPublishersViewersAndThumbnails(t *testing.T) {
	sessions := &fakeIngestSessions{
		starts: []*periscopepb.TenantIngestStart{{StreamId: "s1", SourceAddress: "203.0.113.9", CountryCode: "BR"}, {StreamId: "other", SourceAddress: "192.0.2.1"}},
		status: map[string]*periscopepb.StreamStatusResponse{"s1": {Status: "live", CurrentViewers: 412, PeakViewers: 900}},
	}
	var out bytes.Buffer
	if err := runStreamInspect(context.Background(), &out, fakeStreamInspector{}, sessions, "jwt", "pb", time.Now().Add(-time.Hour), false); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"203.0.113.9", "BR", "412", "900", "operator_view=1.ab", "piracy"} {
		if !strings.Contains(text, want) {
			t.Fatalf("inspect output lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "192.0.2.1") {
		t.Fatalf("inspect listed another stream's publisher:\n%s", text)
	}
}
