package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestAssetShareInputsAndOutput(t *testing.T) {
	if lifetime, err := parseAssetShareLifetime("7d"); err != nil || lifetime != 7*24*time.Hour {
		t.Fatalf("7d lifetime = %s, %v", lifetime, err)
	}
	if _, err := parseAssetShareLifetime("8d"); err == nil {
		t.Fatal("accepted an excessive grant lifetime")
	}
	if destination, err := parseAssetShareDestination("s3://customer-bucket/support/copy.mkv"); err != nil || destination.Path != "/support/copy.mkv" {
		t.Fatalf("invalid destination: %v, %v", destination, err)
	}
	for _, value := range []string{"s3://customer-bucket", "s3://customer-bucket/../key", "s3://customer-bucket/key?query=invalid"} {
		if _, err := parseAssetShareDestination(value); err == nil {
			t.Errorf("accepted %q", value)
		}
	}
	grant := &foghornpb.ShareAssetResponse{
		DownloadUrl: "https://store.invalid/presigned", Filename: "copy.mkv", SizeBytes: 5 << 30, ExpiresAt: timestamppb.Now(),
	}
	var output strings.Builder
	if err := writeAssetShare(&output, grant, "s3://customer-bucket/copy.mkv", true); err != nil || strings.Contains(output.String(), grant.GetDownloadUrl()) {
		t.Fatalf("push result includes the download URL: %q, %v", output.String(), err)
	}
}

func TestAssetShareRecordsTheAuditBeforeIssuingANamedGrant(t *testing.T) {
	identity := &commodorepb.AdminResolveAssetResponse{
		TenantId: "4f1c2e1a-0000-4000-8000-000000000001", ArtifactHash: "chapterhash", ArtifactType: "chapter",
		DownloadName: &sharedpb.MediaDownloadName{Title: "Friday Show"},
	}
	var order []string
	var audit *commodorepb.AdminRecordDiagnosticReadRequest
	var shared *foghornpb.ShareAssetRequest
	calls := assetShareCalls{
		record: func(_ context.Context, req *commodorepb.AdminRecordDiagnosticReadRequest) error {
			order, audit = append(order, "record"), req
			return nil
		},
		share: func(_ context.Context, req *foghornpb.ShareAssetRequest) (*foghornpb.ShareAssetResponse, error) {
			order, shared = append(order, "share"), req
			return &foghornpb.ShareAssetResponse{Filename: "Friday Show 2026-12-18 2130-2330 UTC.mkv"}, nil
		},
	}
	if _, err := issueAssetShare(t.Context(), calls, identity, 7*24*time.Hour, "s3://customer/copy.mkv", "foghorn-eu"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, ",") != "record,share" {
		t.Fatalf("calls in order %v", order)
	}
	if audit.GetKind() != "asset-share" || audit.GetTargetId() != identity.GetTenantId()+"/chapterhash" || audit.GetService() != "foghorn-eu" ||
		audit.GetDetail() != "lifetime=168h0m0s push=s3://customer/copy.mkv" {
		t.Fatalf("audit %v", audit)
	}
	if shared.GetExpiresSeconds() != 7*24*3600 || shared.GetName().GetTitle() != "Friday Show" || shared.GetArtifactHash() != "chapterhash" {
		t.Fatalf("share request %v", shared)
	}

	order = nil
	calls.record = func(context.Context, *commodorepb.AdminRecordDiagnosticReadRequest) error {
		order = append(order, "record")
		return status.Error(codes.Unavailable, "commodore down")
	}
	if _, err := issueAssetShare(t.Context(), calls, identity, 15*time.Minute, "", ""); err == nil || strings.Join(order, ",") != "record" {
		t.Fatalf("grant issued without an audit record: %v %v", order, err)
	}
}
