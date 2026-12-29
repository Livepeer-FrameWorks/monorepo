//go:build schema_verify

package federation

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
)

// replacingOrigin answers PrepareArtifact as an origin cell that replaced the
// media: ready at its current size and object version, or not found. An
// artifact can instead be answered by an override (a storage redirect, not
// ready, a failed presign), and a storage cell answers for what it holds.
type replacingOrigin struct {
	current  map[string]originVersion
	override map[string]*foghornfederationpb.PrepareArtifactResponse // cluster/hash
	asked    []string
}

type originVersion struct {
	size    uint64
	version string
}

func (o *replacingOrigin) PrepareArtifact(_ context.Context, clusterID, _ string, req *foghornfederationpb.PrepareArtifactRequest) (*foghornfederationpb.PrepareArtifactResponse, error) {
	o.asked = append(o.asked, clusterID+"/"+req.GetArtifactType()+"/"+req.GetArtifactId())
	if r, ok := o.override[clusterID+"/"+req.GetArtifactId()]; ok {
		return r, nil
	}
	v, ok := o.current[req.GetArtifactId()]
	if !ok {
		return &foghornfederationpb.PrepareArtifactResponse{Error: control.PrepareArtifactNotFoundRefusal}, nil
	}
	return &foghornfederationpb.PrepareArtifactResponse{Ready: true, SizeBytes: v.size, ObjectVersion: v.version, Url: "https://s3.example/" + req.GetArtifactId()}, nil
}

type toldDrop struct {
	hash, tenant, version string
	size                  uint64
}

// replacedVersionCase is one cell, with its own pointers, origin answers and
// node drops, for one case of the replaced-version command.
type replacedVersionCase struct {
	t      *testing.T
	ctx    context.Context
	srv    *FederationServer
	origin *replacingOrigin
	drops  []toldDrop
	// incompleteOnce has the next telling of the cell's nodes leave a node
	// without a ledger row, as a failed ledger read or an unjudged node does.
	incompleteOnce bool
}

const (
	replacedVersionTenant      = "00000000-0000-4000-8000-0000000000e2"
	replacedVersionOtherTenant = "00000000-0000-4000-8000-0000000000e3"
)

// cellPeers adds the control cell each peer cluster belongs to, as
// Quartermaster's peer records supply it.
type cellPeers struct {
	staticPeers
	cells map[string]string
}

func (p cellPeers) PeerControlCell(clusterID string) (string, bool) {
	cell, ok := p.cells[clusterID]
	return cell, ok
}

// newReplacedVersionCase adopts a pointer per hash to the origin cell-eu and
// answers for each as the origin does: current, or as overridden.
func newReplacedVersionCase(t *testing.T, conn *sql.DB, current map[string]originVersion, pointers ...string) *replacedVersionCase {
	t.Helper()
	c := &replacedVersionCase{t: t, ctx: context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")}
	queries := foghorndb.New(conn)
	for _, hash := range pointers {
		if _, err := queries.AdoptRemoteArtifact(c.ctx, foghorndb.AdoptRemoteArtifactParams{
			ArtifactHash: hash, ArtifactType: "chapter", TenantID: replacedVersionTenant, InternalName: "vod+" + hash,
			Format: "mkv", SyncStatus: "synced", OriginClusterID: "cell-eu",
		}); err != nil {
			t.Fatal(err)
		}
	}
	previous := dropReplacedVersionOnCellNodes
	dropReplacedVersionOnCellNodes = func(_ context.Context, hash, tenantID string, size uint64, objectVersion string) (map[string]error, bool) {
		if c.incompleteOnce {
			c.incompleteOnce = false
			return map[string]error{"edge-1": errors.New("ledger read failed")}, false
		}
		c.drops = append(c.drops, toldDrop{hash, tenantID, objectVersion, size})
		return nil, true
	}
	t.Cleanup(func() { dropReplacedVersionOnCellNodes = previous })
	c.origin = &replacingOrigin{current: current, override: map[string]*foghornfederationpb.PrepareArtifactResponse{}}
	c.srv = NewFederationServer(FederationServerConfig{
		Logger: logging.NewLogger(), ClusterID: "cell-us", DB: conn,
		PeerManager: cellPeers{
			staticPeers: staticPeers{"cell-eu": "foghorn.eu:18019", "cell-xx": "foghorn.xx:18019", "cell-st": "foghorn.st:18019", "control-eu": "foghorn.eu:18019"},
			cells:       map[string]string{"cell-eu": "control-eu", "control-eu": "control-eu", "cell-xx": "control-xx"},
		}, AllowFederationMutations: true,
	})
	c.srv.originPreparer = c.origin
	return c
}

func (c *replacedVersionCase) command(hash, tenantID, sender string, size uint64, version string) *foghornfederationpb.ForwardArtifactCommandResponse {
	c.t.Helper()
	resp, err := c.srv.ForwardArtifactCommand(c.ctx, &foghornfederationpb.ForwardArtifactCommandRequest{
		Command: ReplacedArtifactVersionCommand, ArtifactHash: hash, TenantId: tenantID,
		CurrentSizeBytes: size, CurrentObjectVersion: version, SenderClusterId: sender,
	})
	if err != nil {
		c.t.Fatalf("replaced %s: %v", hash, err)
	}
	return resp
}

// A cell whose edges relay an artifact from its origin cell has those edges
// drop the previous version when the origin replaces the media: the origin's
// own drop reaches only the origin's nodes, so an edge here would keep the
// running stream of the previous version. Only the origin the pointer records
// can cause a drop, for this cell's pointer to the tenant's artifact, and what
// the nodes keep is what the origin answers when asked directly. An answer is
// settled (no error) only when nothing here relays the artifact or the origin
// says it is gone; any answer that names no current version yet is an error,
// so the origin tells again. Each case has its own pointers and origin.
func TestReplacedArtifactVersionDropsThePreviousVersionOnThisCellsNodes_RealPG(t *testing.T) {
	conn := startFederationRealPG(t)
	const tenant = replacedVersionTenant

	t.Run("the origin's command drops the previous version", func(t *testing.T) {
		const hash = "replacedchapter00000000000000001"
		c := newReplacedVersionCase(t, conn, map[string]originVersion{hash: {1004936, "v2"}}, hash)
		if r := c.command(hash, tenant, "cell-eu", 1004936, "v2"); !r.GetHandled() || r.GetError() != "" {
			t.Fatalf("command from the origin = %+v, want handled", r)
		}
		if len(c.drops) != 1 || c.drops[0] != (toldDrop{hash, tenant, "v2", 1004936}) {
			t.Fatalf("drops = %+v, want one of %s at the origin's 1004936 bytes, v2", c.drops, hash)
		}
		if len(c.origin.asked) != 1 || c.origin.asked[0] != "cell-eu/vod/"+hash {
			t.Fatalf("origin asked %v, want the vod version of %s from cell-eu", c.origin.asked, hash)
		}
		var size int64
		if err := conn.QueryRow(`SELECT COALESCE(size_bytes, 0) FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&size); err != nil || size != 1004936 {
			t.Fatalf("pointer size = %d, %v; want the origin's current 1004936", size, err)
		}
		// Telling the nodes the same version again is harmless.
		c.command(hash, tenant, "cell-eu", 1004936, "v2")
		if len(c.drops) != 2 || c.drops[1] != c.drops[0] {
			t.Fatalf("repeated command drops = %+v, want the same drop again", c.drops)
		}
	})

	t.Run("a cell whose nodes were not all told answers an error, and the next command tells them", func(t *testing.T) {
		const hash = "incompletecell000000000000000001"
		c := newReplacedVersionCase(t, conn, map[string]originVersion{hash: {1004936, "v2"}}, hash)
		c.incompleteOnce = true
		if r := c.command(hash, tenant, "cell-eu", 1004936, "v2"); r.GetHandled() || r.GetError() == "" {
			t.Errorf("command while a node got no ledger row = %+v, want an error so the origin tells again", r)
		}
		if r := c.command(hash, tenant, "cell-eu", 1004936, "v2"); !r.GetHandled() || r.GetError() != "" || len(c.drops) != 1 {
			t.Fatalf("next command = %+v, drops %+v; want handled with the nodes told", r, c.drops)
		}
	})

	t.Run("a repair of the same size is a new version", func(t *testing.T) {
		const hash = "samesizechapter00000000000000001"
		c := newReplacedVersionCase(t, conn, map[string]originVersion{hash: {4096, "v7"}}, hash)
		if r := c.command(hash, tenant, "cell-eu", 4096, "v7"); !r.GetHandled() {
			t.Fatalf("same-size repair command = %+v, want handled", r)
		}
		if len(c.drops) != 1 || c.drops[0] != (toldDrop{hash, tenant, "v7", 4096}) {
			t.Fatalf("drops = %+v, want v7 at 4096 bytes", c.drops)
		}
	})

	t.Run("the control cell that serves the origin cluster is the origin", func(t *testing.T) {
		const hash = "servingcell000000000000000000001"
		c := newReplacedVersionCase(t, conn, map[string]originVersion{hash: {1004936, "v2"}}, hash)
		if r := c.command(hash, tenant, "control-eu", 1004936, "v2"); !r.GetHandled() || r.GetError() != "" || len(c.drops) != 1 {
			t.Fatalf("command from the cell serving the origin cluster = %+v, drops %+v; want handled with the nodes told", r, c.drops)
		}
	})

	t.Run("a cell of another control cell is refused", func(t *testing.T) {
		const hash = "othercell00000000000000000000001"
		c := newReplacedVersionCase(t, conn, map[string]originVersion{hash: {1004936, "v2"}}, hash)
		for _, sender := range []string{"control-xx", "cell-unknown"} {
			if r := c.command(hash, tenant, sender, 1004936, "v2"); r.GetHandled() || r.GetError() == "" {
				t.Errorf("command from %s = %+v, want refused", sender, r)
			}
		}
		if len(c.drops) != 0 || len(c.origin.asked) != 0 {
			t.Fatalf("drops %+v, origin asked %v; want neither", c.drops, c.origin.asked)
		}
	})

	t.Run("a cell that is not the origin is refused", func(t *testing.T) {
		const hash = "forgedsender00000000000000000001"
		c := newReplacedVersionCase(t, conn, map[string]originVersion{hash: {1004936, "v2"}}, hash)
		if r := c.command(hash, tenant, "cell-xx", 1004936, "v2"); r.GetHandled() || r.GetError() == "" {
			t.Fatalf("command from a cell that is not the origin = %+v, want refused", r)
		}
		if len(c.drops) != 0 || len(c.origin.asked) != 0 {
			t.Fatalf("drops %+v, origin asked %v; want neither", c.drops, c.origin.asked)
		}
	})

	t.Run("nothing here relays the artifact", func(t *testing.T) {
		const hash = "otherstenant00000000000000000001"
		c := newReplacedVersionCase(t, conn, map[string]originVersion{hash: {1004936, "v2"}}, hash)
		if r := c.command(hash, replacedVersionOtherTenant, "cell-eu", 1004936, "v2"); r.GetHandled() || r.GetError() != "" {
			t.Errorf("command for another tenant = %+v, want nothing done and settled", r)
		}
		if r := c.command("unknownpointer000000000000000001", tenant, "cell-eu", 1004936, "v2"); r.GetHandled() || r.GetError() != "" {
			t.Errorf("command without a pointer = %+v, want nothing done and settled", r)
		}
		if len(c.drops) != 0 {
			t.Fatalf("drops = %+v, want none", c.drops)
		}
	})

	t.Run("the origin deleted the artifact since", func(t *testing.T) {
		const hash = "deletedorigin0000000000000000001"
		c := newReplacedVersionCase(t, conn, map[string]originVersion{}, hash)
		if r := c.command(hash, tenant, "cell-eu", 1004936, "v2"); r.GetHandled() || r.GetError() != "" {
			t.Fatalf("command for an artifact the origin deleted = %+v, want nothing done and settled", r)
		}
		if len(c.drops) != 0 {
			t.Fatalf("drops = %+v, want none", c.drops)
		}
	})

	t.Run("two quick replaces: the stale command is retried and the newest acts", func(t *testing.T) {
		const hash = "twoquickreplaces0000000000000001"
		c := newReplacedVersionCase(t, conn, map[string]originVersion{hash: {1004936, "v3"}}, hash)
		if r := c.command(hash, tenant, "cell-eu", 1004936, "v2"); r.GetHandled() || r.GetError() == "" {
			t.Errorf("stale command = %+v, want nothing done and an error, so it is never taken as done", r)
		}
		if r := c.command(hash, tenant, "cell-eu", 2000, "v2"); r.GetHandled() || r.GetError() == "" {
			t.Errorf("command of another size = %+v, want nothing done and an error", r)
		}
		if len(c.drops) != 0 {
			t.Fatalf("drops = %+v, want none from a stale command", c.drops)
		}
		if r := c.command(hash, tenant, "cell-eu", 1004936, "v3"); !r.GetHandled() || len(c.drops) != 1 || c.drops[0].version != "v3" {
			t.Fatalf("newest command = %+v, drops %+v; want handled with v3", r, c.drops)
		}
	})

	for _, tc := range []struct {
		name, hash string
		answer     *foghornfederationpb.PrepareArtifactResponse
	}{
		{"not stored yet, then the version", "notstoredyet00000000000000000001", &foghornfederationpb.PrepareArtifactResponse{Ready: false}},
		{"not ready, then the version", "notreadyyet000000000000000000001", &foghornfederationpb.PrepareArtifactResponse{Error: control.PrepareArtifactNotReadyRefusal}},
		{"presign failure, then success", "presignfailure000000000000000001", &foghornfederationpb.PrepareArtifactResponse{Error: "failed to generate download URL"}},
		{"inconsistent metadata, then the version", "inconsistentmeta0000000000000001", &foghornfederationpb.PrepareArtifactResponse{Error: "artifact metadata inconsistent: s3 location without synced status"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newReplacedVersionCase(t, conn, map[string]originVersion{tc.hash: {2048, "v5"}}, tc.hash)
			c.origin.override["cell-eu/"+tc.hash] = tc.answer
			if r := c.command(tc.hash, tenant, "cell-eu", 2048, "v5"); r.GetHandled() || r.GetError() == "" {
				t.Errorf("command while the origin answers %+v = %+v, want an error so the origin tells again", tc.answer, r)
			}
			if len(c.drops) != 0 {
				t.Fatalf("drops = %+v, want none while the origin names no current version", c.drops)
			}
			delete(c.origin.override, "cell-eu/"+tc.hash)
			if r := c.command(tc.hash, tenant, "cell-eu", 2048, "v5"); !r.GetHandled() || len(c.drops) != 1 || c.drops[0] != (toldDrop{tc.hash, tenant, "v5", 2048}) {
				t.Fatalf("command once the origin answers the version = %+v, drops %+v; want handled with v5 at 2048 bytes", r, c.drops)
			}
		})
	}

	t.Run("an origin whose storage is another cluster names the version in its redirect", func(t *testing.T) {
		// media-us stands for a cluster this cell serves, cell-st for another
		// cell's: the origin's answer decides either way, and no storage cell
		// is asked.
		for i, storage := range []string{"media-us", "cell-st"} {
			hash := []string{"redirectserved000000000000000001", "redirectother0000000000000000001"}[i]
			c := newReplacedVersionCase(t, conn, map[string]originVersion{hash: {8192, "v4"}}, hash)
			c.origin.override["cell-eu/"+hash] = &foghornfederationpb.PrepareArtifactResponse{RedirectClusterId: storage, SizeBytes: 8192, ObjectVersion: "v4"}
			if r := c.command(hash, tenant, "cell-eu", 8192, "v4"); !r.GetHandled() || r.GetError() != "" {
				t.Errorf("command for storage in %s = %+v, want handled", storage, r)
			}
			if len(c.origin.asked) != 1 || c.origin.asked[0] != "cell-eu/vod/"+hash {
				t.Errorf("storage in %s: asked %v, want only the origin", storage, c.origin.asked)
			}
			if len(c.drops) != 1 || c.drops[0] != (toldDrop{hash, tenant, "v4", 8192}) {
				t.Errorf("storage in %s: drops = %+v, want v4 at 8192 bytes", storage, c.drops)
			}
		}
	})

	t.Run("a redirect that names no version is told again", func(t *testing.T) {
		const hash = "redirectnoversion000000000000001"
		c := newReplacedVersionCase(t, conn, map[string]originVersion{hash: {8192, "v4"}}, hash)
		c.origin.override["cell-eu/"+hash] = &foghornfederationpb.PrepareArtifactResponse{RedirectClusterId: "cell-st"}
		if r := c.command(hash, tenant, "cell-eu", 8192, "v4"); r.GetHandled() || r.GetError() == "" {
			t.Errorf("command while the origin's redirect names no version = %+v, want an error so the origin tells again", r)
		}
		if len(c.drops) != 0 || len(c.origin.asked) != 1 {
			t.Fatalf("drops %+v, asked %v; want no drops and only the origin asked", c.drops, c.origin.asked)
		}
	})
}
