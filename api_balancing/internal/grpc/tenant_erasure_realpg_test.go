//go:build schema_verify

package grpc

import (
	"context"
	"testing"

	"frameworks/api_balancing/internal/balancer"
	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/storage"
	"frameworks/api_balancing/internal/tenanterasure"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	erasurepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/erasure"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The erasure goes through the delete calls of a tenant, so every kind of
// artifact in every state ends deleted, with the operator as the requester.
func TestEraseTenantMediaDeletesEveryKind_RealPG(t *testing.T) {
	db := startFoghornGRPCRealPG(t)
	control.SetDB(db)
	t.Cleanup(func() { control.SetDB(nil) })
	logger := logging.NewLogger()
	// A clip's thumbnails are queued for the store of the cell; nothing here calls it.
	store, err := storage.NewS3Client(storage.S3Config{Bucket: "cell", Region: "eu-1", Endpoint: "http://127.0.0.1:1", AccessKey: "a", SecretKey: "b"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	control.SetS3Client(store)
	t.Cleanup(func() { control.SetS3Client(nil) })
	server := &FoghornGRPCServer{db: db, logger: logger, lb: balancer.NewLoadBalancer(logger)}
	const tenant, other = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	service := context.WithValue(t.Context(), ctxkeys.KeyAuthType, "service")
	request := &foghornpb.EraseTenantMediaRequest{TenantId: tenant, RequestId: "44444444-4444-4444-8444-444444444444", RequestedByUserId: "33333333-3333-4333-8333-333333333333"}
	if _, err := server.EraseTenantMedia(service, request); status.Code(err) != codes.Unavailable {
		t.Fatalf("err = %v, want Unavailable without an eraser", err)
	}
	server.SetTenantEraser(&tenanterasure.Eraser{DB: db, Logger: logger, Nodes: func() (map[string]string, error) { return map[string]string{}, nil },
		Confirm: func(context.Context, string, string) ([]*erasurepb.ErasureBlocker, error) { return nil, nil }})

	for _, row := range []struct{ hash, kind, status, origin, tenant string }{
		{"clip-ready", "clip", "ready", "", tenant},
		{"clip-failed", "clip", "failed", "", tenant},
		{"dvr-recording", "dvr", "recording", "", tenant},
		{"dvr-done", "dvr", "completed", "", tenant},
		{"vod-ready", "vod", "ready", "", tenant},
		{"vod-uploading", "vod", "uploading", "", tenant},
		{"vod-processing", "vod", "processing", "", tenant},
		{"chapter", "vod", "ready", "dvr_chapter", tenant},
		{"other-clip", "clip", "ready", "", other},
	} {
		if _, err := db.ExecContext(t.Context(), `INSERT INTO foghorn.artifacts(artifact_hash,artifact_type,status,origin_type,tenant_id,stream_internal_name,operator_retain_until)
			VALUES($1,$2,$3,NULLIF($4,''),$5,'show',NOW()+INTERVAL '1 year')`, row.hash, row.kind, row.status, row.origin, row.tenant); err != nil {
			t.Fatal(err)
		}
	}
	response, err := server.EraseTenantMedia(service, request)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range response.GetRemaining() {
		if item.GetKind() == "artifact" && item.GetName() != "" || item.GetKind() == "live_stream" {
			t.Errorf("deletion failed: %v", item)
		}
	}
	rows, err := db.QueryContext(t.Context(), `SELECT artifact_hash, status FROM foghorn.artifacts`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var hash, got string
		if err := rows.Scan(&hash, &got); err != nil {
			t.Fatal(err)
		}
		want := "deleted"
		switch hash {
		case "other-clip":
			want = "ready"
		case "vod-uploading":
			want = "aborting"
		}
		if got != want {
			t.Errorf("%s is %s, want %s", hash, got, want)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
