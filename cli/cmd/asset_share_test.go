package cmd

import (
	"strings"
	"testing"
	"time"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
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
