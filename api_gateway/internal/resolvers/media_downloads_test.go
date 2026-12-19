package resolvers

import (
	"context"
	"testing"
	"time"

	"frameworks/api_gateway/graph/model"
	"frameworks/api_gateway/internal/clients/clientstest"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/globalid"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func mediaGrant() *sharedpb.CreateMediaDownloadResponse {
	return &sharedpb.CreateMediaDownloadResponse{
		Url: "https://store/chapter.mkv", ExpiresAt: timestamppb.New(time.Now().Add(15 * time.Minute)),
		SizeBytes: 5 << 30, Filename: "Friday Show 2026-12-18 2130-2330 UTC.mkv", ArtifactType: "chapter",
	}
}

func TestMediaDownloadRequiresStreamsReadAndDecodesMediaIDs(t *testing.T) {
	var seen []string
	client := &clientstest.FakeCommodore{CreateMediaDownloadFn: func(_ context.Context, req *sharedpb.CreateMediaDownloadRequest) (*sharedpb.CreateMediaDownloadResponse, error) {
		if req.GetName() != nil || req.GetTenantId() != "" {
			t.Fatalf("gateway forwarded caller-controlled naming or tenant: %v", req)
		}
		seen = append(seen, req.GetArtifactHash())
		return mediaGrant(), nil
	}}
	r := commoR(client)
	if _, err := r.DoCreateMediaDownload(context.Background(), "chapter-hash"); err == nil {
		t.Fatal("anonymous media download accepted")
	}
	noScope := context.WithValue(clientstest.AuthedCtx("media-download-scope"), ctxkeys.KeyAuthType, "api_token")
	noScope = context.WithValue(noScope, ctxkeys.KeyPermissions, []string{"billing:read"})
	if _, err := r.DoCreateMediaDownload(noScope, "chapter-hash"); err == nil {
		t.Fatal("token without streams:read issued a download")
	}
	ctx := clientstest.AuthedCtx("media-download-ids-" + time.Now().Format(time.RFC3339Nano))
	for _, id := range []string{globalid.Encode(globalid.TypeClip, "clip-hash"), globalid.Encode(globalid.TypeVodAsset, "chapter-hash"), "ChapterPlayback"} {
		result, err := r.DoCreateMediaDownload(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		grant, ok := result.(*model.MediaDownload)
		if !ok || grant.URL != "https://store/chapter.mkv" || grant.Filename != "Friday Show 2026-12-18 2130-2330 UTC.mkv" || grant.SizeBytes != 5<<30 {
			t.Fatalf("%s: wrong grant %T %+v", id, result, result)
		}
	}
	if len(seen) != 3 || seen[0] != "clip-hash" || seen[1] != "chapter-hash" || seen[2] != "ChapterPlayback" {
		t.Fatalf("forwarded identifiers %v", seen)
	}
	result, err := r.DoCreateMediaDownload(ctx, globalid.Encode(globalid.TypeStream, "stream-id"))
	if _, ok := result.(*model.ValidationError); err != nil || !ok {
		t.Fatalf("a stream ID is not media: %T %v", result, err)
	}
}

func TestMediaDownloadSharesTheTenantLimitWithOriginalDownloads(t *testing.T) {
	calls := 0
	client := &clientstest.FakeCommodore{
		CreateMediaDownloadFn: func(context.Context, *sharedpb.CreateMediaDownloadRequest) (*sharedpb.CreateMediaDownloadResponse, error) {
			calls++
			return mediaGrant(), nil
		},
		CreateVodOriginalDownloadFn: func(context.Context, *sharedpb.CreateVodOriginalDownloadRequest) (*sharedpb.CreateVodOriginalDownloadResponse, error) {
			calls++
			return &sharedpb.CreateVodOriginalDownloadResponse{Url: "https://store/original", ExpiresAt: timestamppb.Now(), SizeBytes: 1, Filename: "a.mov"}, nil
		},
	}
	r := commoR(client)
	ctx := clientstest.AuthedCtx("media-download-limit-" + time.Now().Format(time.RFC3339Nano))
	for i := 0; i < originalDownloadBurst-1; i++ {
		if result, err := r.DoCreateMediaDownload(ctx, "chapter-hash"); err != nil {
			t.Fatal(err)
		} else if _, ok := result.(*model.MediaDownload); !ok {
			t.Fatalf("grant %d refused: %+v", i, result)
		}
	}
	if result, err := r.DoCreateVodOriginalDownload(ctx, "asset"); err != nil {
		t.Fatal(err)
	} else if _, ok := result.(*model.VodOriginalDownload); !ok {
		t.Fatalf("original refused inside the burst: %+v", result)
	}
	result, err := r.DoCreateMediaDownload(ctx, "chapter-hash")
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := result.(*model.ValidationError); !ok || v.Message != "Too many download requests; try again shortly" {
		t.Fatalf("burst exceeded but got %T %+v", result, result)
	}
	if calls != originalDownloadBurst {
		t.Fatalf("issued %d grants, want %d", calls, originalDownloadBurst)
	}
}

func TestMediaDownloadExplainsRefusals(t *testing.T) {
	for _, test := range []struct {
		err  error
		want string
		kind string
	}{
		{status.Error(codes.NotFound, "media not found"), "Media not found", "notfound"},
		{status.Error(codes.FailedPrecondition, "This media is still being saved to storage; try again shortly"), "This media is still being saved to storage; try again shortly", "validation"},
		{status.Error(codes.FailedPrecondition, "This media has expired"), "This media has expired", "validation"},
		{status.Error(codes.ResourceExhausted, "Too many download requests; try again shortly"), "Too many download requests; try again shortly", "validation"},
		{status.Error(codes.InvalidArgument, "media id is required"), "media id is required", "validation"},
	} {
		client := &clientstest.FakeCommodore{CreateMediaDownloadFn: func(context.Context, *sharedpb.CreateMediaDownloadRequest) (*sharedpb.CreateMediaDownloadResponse, error) {
			return nil, test.err
		}}
		result, err := commoR(client).DoCreateMediaDownload(clientstest.AuthedCtx("media-download-refusal-"+test.want), "chapter-hash")
		if err != nil {
			t.Fatal(err)
		}
		switch value := result.(type) {
		case *model.NotFoundError:
			if test.kind != "notfound" || value.Message != test.want {
				t.Fatalf("%v -> %+v", test.err, value)
			}
		case *model.ValidationError:
			if test.kind != "validation" || value.Message != test.want {
				t.Fatalf("%v -> %+v", test.err, value)
			}
		default:
			t.Fatalf("%v -> %T", test.err, result)
		}
	}
}
