//go:build schema_verify

package grpc

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type mediaErasingCell struct {
	foghornpb.UnimplementedTenantControlServiceServer
	mu       sync.Mutex
	requests []*foghornpb.EraseTenantMediaRequest
	left     []*foghornpb.TenantMediaRemaining
	lost     []*foghornpb.TenantMediaRemaining
}

func (c *mediaErasingCell) EraseTenantMedia(_ context.Context, req *foghornpb.EraseTenantMediaRequest) (*foghornpb.EraseTenantMediaResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests = append(c.requests, req)
	return &foghornpb.EraseTenantMediaResponse{Remaining: c.left, Unconfirmed: c.lost}, nil
}

// Every cell that ever served or stored the account takes part, a cell without
// an answer is named, and streams go through their usual deletion.
func TestEraseTenantMediaReportsEveryCell_RealPG(t *testing.T) {
	db := openErasureDatabase(t)
	server := newTenantFanoutTestServer(t, &clusterRoute{})
	server.db = db
	kicks := 0
	server.streamCleanupKickFn = func() { kicks++ }
	tenant, user, stream, _ := seedDeleteStopStream(t, db)
	other, _, _, _ := seedDeleteStopStream(t, db)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// No stream was ever live in the storage cluster; only the clip names it.
	exec(`INSERT INTO commodore.clips(tenant_id,user_id,stream_id,clip_hash,internal_name,playback_id,start_time,duration,origin_cluster_id,storage_cluster_id)
		VALUES($1,$2,$3,'erased-clip','erased-clip','erased-clip',0,1,'delete-stop-cell','storage-cell')`, tenant, user, stream)
	live := &mediaErasingCell{left: []*foghornpb.TenantMediaRemaining{{Kind: "edge_copy", Name: "edge-7", Count: 3, Detail: "not reached"}}}
	storage := &mediaErasingCell{}
	server.foghornDiscovery.Store("delete-stop-cell", &foghornDiscoveryEntry{at: time.Now(), addrs: []string{startTenantControlTestServer(t, live)}})
	server.foghornDiscovery.Store("storage-cell", &foghornDiscoveryEntry{at: time.Now()})

	if _, err := server.EraseTenantMedia(t.Context(), tenant, "operator-1"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err = %v, want a refusal of an open account", err)
	}
	exec(`INSERT INTO commodore.tenant_account_states(tenant_id,closed_at,closed_by) VALUES($1,NOW(),'op') ON CONFLICT (tenant_id) DO UPDATE SET closed_at=NOW(),closed_by='op'`, tenant)
	if _, err := server.EraseTenantMedia(t.Context(), tenant, "operator-1"); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("err = %v, want a refusal without an erasure request", err)
	}
	exec(`INSERT INTO commodore.account_erasures(tenant_id,reference,verification_method,requested_by,media_cells) VALUES($1,'T-1','letter','operator-1','{delete-stop-cell,storage-cell}')`, tenant)
	server.controlRecipientLookup = func(context.Context, *quartermasterpb.GetTenantControlRecipientsRequest) (*quartermasterpb.GetTenantControlRecipientsResponse, error) {
		t.Error("the cells were read again")
		return nil, status.Error(codes.Unavailable, "forgotten")
	}
	erase := func(want ...string) MediaErasure {
		t.Helper()
		result, err := server.EraseTenantMedia(t.Context(), tenant, "operator-1")
		if err != nil {
			t.Fatal(err)
		}
		remaining := result.Remaining
		var got []string
		for _, item := range remaining {
			got = append(got, item.Cell+"/"+item.Kind+"/"+item.Name)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("remaining = %+v, want %v", remaining, want)
		}
		return result
	}
	erase("/stream/", "delete-stop-cell/edge_copy/edge-7", "storage-cell/cell/storage-cell")
	var obligations, untouched int
	if err := db.QueryRowContext(t.Context(), `SELECT (SELECT count(*) FROM commodore.stream_cleanup_outbox WHERE tenant_id=$1),
		(SELECT count(*) FROM commodore.streams WHERE tenant_id=$2 AND deleted_at IS NULL)`, tenant, other).Scan(&obligations, &untouched); err != nil {
		t.Fatal(err)
	}
	if obligations != 1 || kicks != 1 || untouched != 1 {
		t.Errorf("%d cleanup obligations, %d worker kicks and %d streams of the other account, want one of each", obligations, kicks, untouched)
	}
	if request := live.requests[0]; !request.GetStreamsPending() || request.GetTenantId() != tenant || request.GetRequestedByUserId() != "operator-1" {
		t.Errorf("request = %v", request)
	}

	// No row names the storage cell any more.
	exec(`DELETE FROM commodore.clips WHERE tenant_id=$1`, tenant)
	exec(`DELETE FROM commodore.streams WHERE tenant_id=$1`, tenant)
	server.foghornDiscovery.Store("delete-stop-cell", &foghornDiscoveryEntry{at: time.Now(), addrs: []string{startTenantControlTestServer(t, &mediaErasingCell{})}})
	server.foghornDiscovery.Store("storage-cell", &foghornDiscoveryEntry{at: time.Now(), addrs: []string{startTenantControlTestServer(t, storage)}})
	erase()
	if len(storage.requests) != 1 || storage.requests[0].GetStreamsPending() {
		t.Errorf("requests of the storage cell = %v, want one without pending streams", storage.requests)
	}

	// An operator retired a cell that is gone for good: it cannot be asked and
	// blocks no longer. One that answers is still asked.
	storage.lost = []*foghornpb.TenantMediaRemaining{{Kind: "object_versions", Name: "bucket-1", Count: 1}}
	server.foghornDiscovery.Store("delete-stop-cell", &foghornDiscoveryEntry{at: time.Now()})
	erase("delete-stop-cell/cell/delete-stop-cell")
	exec(`INSERT INTO commodore.retired_ingest_cells(cell_id,retired_by,reason) VALUES('delete-stop-cell','op','gone'),('storage-cell','op','gone')`)
	server.foghornDiscovery.Store("delete-stop-cell", &foghornDiscoveryEntry{at: time.Now()})
	result := erase()
	var lost []string
	for _, item := range result.Unconfirmed {
		lost = append(lost, item.Cell+"/"+item.Kind+"/"+item.Name)
	}
	if want := []string{"delete-stop-cell/cell/delete-stop-cell", "storage-cell/object_versions/bucket-1"}; !slices.Equal(lost, want) {
		t.Errorf("unconfirmed = %v, want %v", lost, want)
	}
}
