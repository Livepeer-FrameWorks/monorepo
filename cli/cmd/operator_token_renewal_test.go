package cmd

import (
	"context"
	"testing"

	"frameworks/cli/pkg/inventory"

	fhclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
)

// renewOperatorTokenAfterFirstCall stubs the credential store: it hands out
// the start token until the first call is made, then the renewed one.
func renewOperatorTokenAfterFirstCall(t *testing.T) (renew func()) {
	t.Helper()
	previous := resolveOperatorToken
	t.Cleanup(func() { resolveOperatorToken = previous })
	current := "token-at-start"
	resolveOperatorToken = func() (string, error) { return current, nil }
	return func() { current = "token-after-refresh" }
}

func assertRenewedAfterFirst(t *testing.T, what string, sent []string) {
	t.Helper()
	if len(sent) < 2 {
		t.Fatalf("%s made %d calls, want at least 2", what, len(sent))
	}
	for i, token := range sent {
		want := "token-after-refresh"
		if i == 0 {
			want = "token-at-start"
		}
		if token != want {
			t.Fatalf("%s call %d sent %q, want %q (all sent: %v)", what, i+1, token, want, sent)
		}
	}
}

// A storage audit pages through every namespace of every cell and outlives
// the 15-minute token it started with; each page sends the current token.
func TestStorageAuditPagesSendTheCurrentOperatorToken(t *testing.T) {
	renew := renewOperatorTokenAfterFirstCall(t)
	var sent []string
	audit := func(ctx context.Context, req *foghornpb.AuditStorageAttemptsRequest) (*foghornpb.AuditStorageAttemptsResponse, error) {
		sent = append(sent, fhclient.OperatorBearer(ctx))
		renew()
		page := &foghornpb.AuditStorageAttemptsResponse{BackendId: "backend"}
		if req.GetCursor() == "" {
			page.NextCursor = "page-2"
		}
		return page, nil
	}
	report := storageAuditReport{objectIndex: make(map[string]int)}
	if _, err := collectStorageAudit(context.Background(), audit, &report, "foghorn-eu", "token-at-start", false); err != nil {
		t.Fatal(err)
	}
	if err := collectStorageRecords(context.Background(), audit, &report, "foghorn-eu", "token-at-start"); err != nil {
		t.Fatal(err)
	}
	assertRenewedAfterFirst(t, "storage audit", sent)
}

// A tenant export reads the Commodore catalog and the Foghorn object listing
// page by page while it copies media; each page sends the current token.
func TestTenantExportPagesSendTheCurrentOperatorToken(t *testing.T) {
	renew := renewOperatorTokenAfterFirstCall(t)
	var catalogSent []string
	list := func(ctx context.Context, req *commodorepb.AdminListTenantMediaCatalogRequest) (*commodorepb.AdminListTenantMediaCatalogResponse, error) {
		catalogSent = append(catalogSent, ctxkeys.GetJWTToken(ctx))
		renew()
		if req.GetAfterHash() == "" {
			return &commodorepb.AdminListTenantMediaCatalogResponse{NextHash: "hash-1"}, nil
		}
		return &commodorepb.AdminListTenantMediaCatalogResponse{}, nil
	}
	if _, err := loadTenantExportCatalog(context.Background(), list, "token-at-start", "tenant"); err != nil {
		t.Fatal(err)
	}
	assertRenewedAfterFirst(t, "tenant catalog", catalogSent)

	renew = renewOperatorTokenAfterFirstCall(t)
	var exportSent []string
	exportList := func(ctx context.Context, req *foghornpb.ListTenantMediaExportRequest) (*foghornpb.ListTenantMediaExportResponse, error) {
		exportSent = append(exportSent, fhclient.OperatorBearer(ctx))
		renew()
		page := &foghornpb.ListTenantMediaExportResponse{BackendId: "backend"}
		if req.GetCursor() == "" {
			page.NextCursor = "page-2"
		}
		return page, nil
	}
	result := &tenantExportManifest{TenantID: "tenant"}
	if _, err := collectTenantExportCell(context.Background(), exportList, nil, result, map[string]string{}, nil, "token-at-start"); err != nil {
		t.Fatal(err)
	}
	assertRenewedAfterFirst(t, "tenant export listing", exportSent)
}

// An asset inspection pages through the asset's objects; each page sends the
// current token.
func TestAssetInspectPagesSendTheCurrentOperatorToken(t *testing.T) {
	renew := renewOperatorTokenAfterFirstCall(t)
	var sent []string
	src := assetInspectSource{inspect: func(ctx context.Context, _ string, req *foghornpb.InspectAssetRequest) (*foghornpb.InspectAssetResponse, error) {
		sent = append(sent, fhclient.OperatorBearer(ctx))
		renew()
		page := &foghornpb.InspectAssetResponse{TenantId: "tenant", ArtifactHash: "asset"}
		if req.GetObjectCursor() == "" {
			page.NextObjectCursor = "page-2"
		}
		return page, nil
	}}
	if _, err := collectAssetInventory(context.Background(), src, "token-at-start", "", &commodorepb.AdminResolveAssetResponse{TenantId: "tenant", ArtifactHash: "asset"}); err != nil {
		t.Fatal(err)
	}
	assertRenewedAfterFirst(t, "asset inspect", sent)
}

type mediaRetentionPages func(context.Context, string, *foghornpb.AuditMediaRetentionRequest) (*foghornpb.AuditMediaRetentionResponse, error)

func (mediaRetentionPages) Manifest(context.Context) (*inventory.Manifest, error) { return nil, nil }

func (f mediaRetentionPages) AuditMediaRetention(ctx context.Context, entry string, req *foghornpb.AuditMediaRetentionRequest) (*foghornpb.AuditMediaRetentionResponse, error) {
	return f(ctx, entry, req)
}

// A media retention diagnosis pages through every artifact of a cell; each
// page sends the current token.
func TestMediaRetentionPagesSendTheCurrentOperatorToken(t *testing.T) {
	renew := renewOperatorTokenAfterFirstCall(t)
	var sent []string
	src := mediaRetentionPages(func(ctx context.Context, _ string, req *foghornpb.AuditMediaRetentionRequest) (*foghornpb.AuditMediaRetentionResponse, error) {
		sent = append(sent, fhclient.OperatorBearer(ctx))
		renew()
		page := &foghornpb.AuditMediaRetentionResponse{}
		if req.GetAfterArtifactHash() == "" {
			page.NextArtifactHash = "hash-1"
		}
		return page, nil
	})
	if err := auditMediaRetentionCell(context.Background(), src, "token-at-start", "", "", &mediaRetentionCell{}); err != nil {
		t.Fatal(err)
	}
	assertRenewedAfterFirst(t, "media retention diagnosis", sent)
}
