package grpc

import (
	"context"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	fieldcrypt "github.com/Livepeer-FrameWorks/monorepo/pkg/crypto"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestGetStreamAbuseContextsRequiresServiceAuth(t *testing.T) {
	s := &CommodoreServer{}
	ctx := context.WithValue(ctxAs("u1", testTenantID, "owner"), ctxkeys.KeyAuthType, "jwt")
	_, err := s.GetStreamAbuseContexts(ctx, &commodorepb.GetStreamAbuseContextsRequest{})
	if status.Code(err) != codes.PermissionDenied {
		t.Fatalf("err = %v, want PermissionDenied", err)
	}
}

func TestGetStreamAbuseContextsReadsEachTenantAndReducesURLs(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	db, m, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pushKeys, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "push-target-uri")
	if err != nil {
		t.Fatal(err)
	}
	pullKeys, err := fieldcrypt.NewFieldKeyring("active", []byte("active-field-key-material-32-bytes"), nil, nil, "pull-source-uri")
	if err != nil {
		t.Fatal(err)
	}
	s := &CommodoreServer{db: db, fieldEncryptor: pushKeys, pullSourceEncryptor: pullKeys}
	pullEnc, err := pullKeys.Encrypt("http://line.xtream-panel.example:8080/live/user/pass/123.ts")
	if err != nil {
		t.Fatal(err)
	}
	pushEnc, err := pushKeys.Encrypt("rtmp://relay.iptv-cdn.example/live/secret-key")
	if err != nil {
		t.Fatal(err)
	}
	tenantA, tenantB := uuid.NewString(), uuid.NewString()
	streamA, streamB := uuid.NewString(), uuid.NewString()

	m.ExpectQuery("ListStreamAbuseContexts").WithArgs(tenantA, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"stream_id", "title", "playback_id"}).AddRow(streamA, "beIN Sports 1 HD", "pbA"))
	m.ExpectQuery("ListStreamPullSourcesForAbuse").WithArgs(tenantA, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"stream_id", "source_uri_enc", "enabled"}).AddRow(streamA, pullEnc, true))
	m.ExpectQuery("ListStreamMistSourcesForAbuse").WithArgs(tenantA, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"stream_id", "source_spec", "source_kind"}))
	m.ExpectQuery("ListStreamPushTargetsForAbuse").WithArgs(tenantA, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"id", "stream_id", "platform", "target_uri", "is_enabled", "status"}).
			AddRow(uuid.NewString(), streamA, "custom", pushEnc, true, "pushing"))
	// Tenant B does not own stream B: no rows, and no endpoint reads follow.
	m.ExpectQuery("ListStreamAbuseContexts").WithArgs(tenantB, sqlmock.AnyArg()).
		WillReturnRows(sqlmock.NewRows([]string{"stream_id", "title", "playback_id"}))

	resp, err := s.GetStreamAbuseContexts(ctx, &commodorepb.GetStreamAbuseContextsRequest{Streams: []*commodorepb.StreamAbuseContextRef{
		{TenantId: tenantA, StreamId: streamA},
		{TenantId: tenantB, StreamId: streamB},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = m.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	if len(resp.GetStreams()) != 1 {
		t.Fatalf("streams = %d, want 1", len(resp.GetStreams()))
	}
	got := resp.GetStreams()[0]
	if got.GetTenantId() != tenantA || got.GetTitle() != "beIN Sports 1 HD" || got.GetPlaybackId() != "pbA" {
		t.Fatalf("context = %+v", got)
	}
	hosts := map[string]string{}
	for _, e := range got.GetEndpoints() {
		hosts[e.GetKind()] = e.GetHost()
	}
	if hosts["pull_source"] != "line.xtream-panel.example:8080" && hosts["pull_source"] != "line.xtream-panel.example" {
		t.Fatalf("pull host = %q", hosts["pull_source"])
	}
	if hosts["push_target"] != "relay.iptv-cdn.example" {
		t.Fatalf("push host = %q", hosts["push_target"])
	}
	encoded, err := protojson.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"secret-key", "pass", "/live"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("response leaked %q: %s", secret, encoded)
		}
	}
}

func TestGetStreamAbuseContextsRejectsOversizedAndMalformedRequests(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	s := &CommodoreServer{}
	refs := make([]*commodorepb.StreamAbuseContextRef, streamAbuseContextLimit+1)
	for i := range refs {
		refs[i] = &commodorepb.StreamAbuseContextRef{TenantId: uuid.NewString(), StreamId: uuid.NewString()}
	}
	if _, err := s.GetStreamAbuseContexts(ctx, &commodorepb.GetStreamAbuseContextsRequest{Streams: refs}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("oversized err = %v", err)
	}
	if _, err := s.GetStreamAbuseContexts(ctx, &commodorepb.GetStreamAbuseContextsRequest{Streams: []*commodorepb.StreamAbuseContextRef{{TenantId: "x", StreamId: uuid.NewString()}}}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("malformed err = %v", err)
	}
}
