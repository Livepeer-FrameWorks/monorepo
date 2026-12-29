//go:build schema_verify

package federation

import (
	"context"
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

// A cell whose edges relay an artifact from its origin cell has those edges
// drop the previous version when the origin replaces the media: the origin's
// own drop reaches only the origin's nodes, so an edge here would keep the
// running stream of the previous version. Only the origin the pointer records
// can cause a drop, for this cell's pointer to the tenant's artifact, and what
// the nodes keep is what the origin answers when asked directly: a command
// that disagrees with that answer drops nothing.
func TestReplacedArtifactVersionDropsThePreviousVersionOnThisCellsNodes_RealPG(t *testing.T) {
	conn := startFederationRealPG(t)
	const (
		tenant      = "00000000-0000-4000-8000-0000000000e2"
		otherTenant = "00000000-0000-4000-8000-0000000000e3"
		chapter     = "replacedchapter00000000000000001"
		sameSize    = "samesizechapter00000000000000001"
		unknown     = "unknownpointer000000000000000001"
		deleted     = "deletedorigin0000000000000000001"
		delegated   = "delegatedstorage0000000000000001"
		waiting     = "notstoredyet00000000000000000001"
	)
	ctx := context.WithValue(context.Background(), ctxkeys.KeyAuthType, "service")
	queries := foghorndb.New(conn)
	for _, hash := range []string{chapter, sameSize, deleted, delegated, waiting} {
		if _, err := queries.AdoptRemoteArtifact(ctx, foghorndb.AdoptRemoteArtifactParams{
			ArtifactHash: hash, ArtifactType: "chapter", TenantID: tenant, InternalName: "vod+" + hash,
			Format: "mkv", SyncStatus: "synced", OriginClusterID: "cell-eu",
		}); err != nil {
			t.Fatal(err)
		}
	}

	var drops []toldDrop
	previous := dropReplacedVersionOnCellNodes
	dropReplacedVersionOnCellNodes = func(_ context.Context, hash, tenantID string, size uint64, objectVersion string) map[string]error {
		drops = append(drops, toldDrop{hash, tenantID, objectVersion, size})
		return nil
	}
	t.Cleanup(func() { dropReplacedVersionOnCellNodes = previous })

	origin := &replacingOrigin{
		current: map[string]originVersion{chapter: {1004936, "v2"}, sameSize: {4096, "v7"}, delegated: {8192, "v4"}, waiting: {2048, "v5"}},
		override: map[string]*foghornfederationpb.PrepareArtifactResponse{
			// The origin's storage is held by another cell: it names that cell.
			"cell-eu/" + delegated: {RedirectClusterId: "cell-st"},
			// Not stored yet and no node to relay from.
			"cell-eu/" + waiting: {Ready: false},
		},
	}
	srv := NewFederationServer(FederationServerConfig{
		Logger: logging.NewLogger(), ClusterID: "cell-us", DB: conn,
		PeerManager: staticPeers{"cell-eu": "foghorn.eu:18019", "cell-xx": "foghorn.xx:18019", "cell-st": "foghorn.st:18019"}, AllowFederationMutations: true,
	})
	srv.originPreparer = origin

	command := func(hash, tenantID, sender string, size uint64, version string) *foghornfederationpb.ForwardArtifactCommandResponse {
		t.Helper()
		resp, err := srv.ForwardArtifactCommand(ctx, &foghornfederationpb.ForwardArtifactCommandRequest{
			Command: ReplacedArtifactVersionCommand, ArtifactHash: hash, TenantId: tenantID,
			CurrentSizeBytes: size, CurrentObjectVersion: version, SenderClusterId: sender,
		})
		if err != nil {
			t.Fatalf("replaced %s: %v", hash, err)
		}
		return resp
	}
	pointerSize := func(hash string) int64 {
		t.Helper()
		var size int64
		if err := conn.QueryRow(`SELECT COALESCE(size_bytes, 0) FROM foghorn.artifacts WHERE artifact_hash = $1`, hash).Scan(&size); err != nil {
			t.Fatal(err)
		}
		return size
	}

	if r := command(chapter, tenant, "cell-eu", 1004936, "v2"); !r.GetHandled() || r.GetError() != "" {
		t.Fatalf("command from the origin = %+v, want handled", r)
	}
	if len(drops) != 1 || drops[0] != (toldDrop{chapter, tenant, "v2", 1004936}) {
		t.Fatalf("drops = %+v, want one of %s at the origin's 1004936 bytes, v2", drops, chapter)
	}
	if len(origin.asked) != 1 || origin.asked[0] != "cell-eu/vod/"+chapter {
		t.Fatalf("origin asked %v, want the vod version of %s from cell-eu", origin.asked, chapter)
	}
	if got := pointerSize(chapter); got != 1004936 {
		t.Fatalf("pointer size = %d, want the origin's current 1004936, so this cell's drop ledger retells at it", got)
	}

	// The same command again tells the nodes again; a drop to the same
	// version is harmless.
	command(chapter, tenant, "cell-eu", 1004936, "v2")
	if len(drops) != 2 || drops[1] != drops[0] {
		t.Fatalf("repeated command drops = %+v, want the same drop again", drops)
	}

	// A repair of the same size is a new version too.
	if r := command(sameSize, tenant, "cell-eu", 4096, "v7"); !r.GetHandled() {
		t.Fatalf("same-size repair command = %+v, want handled", r)
	}
	if got := drops[len(drops)-1]; got != (toldDrop{sameSize, tenant, "v7", 4096}) {
		t.Fatalf("same-size repair drop = %+v, want v7 at 4096 bytes", got)
	}

	refused := len(drops)
	// Not the origin: refused before the origin is asked.
	if r := command(chapter, tenant, "cell-xx", 1004936, "v2"); r.GetHandled() || r.GetError() == "" {
		t.Fatalf("command from a cell that is not the origin = %+v, want refused", r)
	}
	// Another tenant's command names no pointer here.
	if r := command(chapter, otherTenant, "cell-eu", 1004936, "v2"); r.GetHandled() || r.GetError() != "" {
		t.Fatalf("command for another tenant = %+v, want nothing done", r)
	}
	// Two quick replaces: the first command arrives after the second replace.
	// It disagrees with the origin's answer and drops nothing; its answer is
	// an error, and the origin's notice holds the newer version anyway.
	origin.current[chapter] = originVersion{1004936, "v3"}
	if r := command(chapter, tenant, "cell-eu", 1004936, "v2"); r.GetHandled() || r.GetError() == "" {
		t.Fatalf("stale command = %+v, want nothing done and an error, so it is never taken as done", r)
	}
	if r := command(chapter, tenant, "cell-eu", 2000, "v2"); r.GetHandled() || r.GetError() == "" {
		t.Fatalf("command of another size = %+v, want nothing done and an error", r)
	}
	// A replace command after the origin deleted the artifact.
	if r := command(deleted, tenant, "cell-eu", 1004936, "v2"); r.GetHandled() || r.GetError() != "" {
		t.Fatalf("command for an artifact the origin deleted = %+v, want nothing done", r)
	}
	// No pointer here at all.
	if r := command(unknown, tenant, "cell-eu", 1004936, "v2"); r.GetHandled() || r.GetError() != "" {
		t.Fatalf("command without a pointer = %+v, want nothing done", r)
	}
	if len(drops) != refused {
		t.Fatalf("drops = %+v, want none from a stale, forged, foreign or pointless command", drops[refused:])
	}

	// An answer that names no current version yet is not final: the command
	// is answered with an error, so the origin tells again, and the next
	// telling acts once the origin answers the version.
	for name, notYet := range map[string]*foghornfederationpb.PrepareArtifactResponse{
		"not stored yet":  {Ready: false},
		"not ready":       {Error: control.PrepareArtifactNotReadyRefusal},
		"presign failure": {Error: "failed to generate download URL"},
		"inconsistent":    {Error: "artifact metadata inconsistent: s3 location without synced status"},
	} {
		origin.override["cell-eu/"+waiting] = notYet
		if r := command(waiting, tenant, "cell-eu", 2048, "v5"); r.GetHandled() || r.GetError() == "" {
			t.Fatalf("%s: command = %+v, want an error so the origin tells again", name, r)
		}
	}
	if len(drops) != refused {
		t.Fatalf("drops = %+v, want none while the origin names no current version", drops[refused:])
	}
	delete(origin.override, "cell-eu/"+waiting)
	if r := command(waiting, tenant, "cell-eu", 2048, "v5"); !r.GetHandled() {
		t.Fatalf("command once the origin answers the version = %+v, want handled", r)
	}
	if got := drops[len(drops)-1]; got != (toldDrop{waiting, tenant, "v5", 2048}) {
		t.Fatalf("drop once stored = %+v, want v5 at 2048 bytes", got)
	}

	// Storage held by another cell: the origin's redirect is followed to the
	// cell that answers the version, as a relay resolve does.
	origin.asked = nil
	if r := command(delegated, tenant, "cell-eu", 8192, "v4"); !r.GetHandled() || r.GetError() != "" {
		t.Fatalf("command for delegated storage = %+v, want handled", r)
	}
	if len(origin.asked) != 2 || origin.asked[1] != "cell-st/vod/"+delegated {
		t.Fatalf("asked %v, want the origin and then the storage cell cell-st", origin.asked)
	}
	if got := drops[len(drops)-1]; got != (toldDrop{delegated, tenant, "v4", 8192}) {
		t.Fatalf("delegated drop = %+v, want v4 at 8192 bytes", got)
	}
	// A storage cell that names yet another cell is refused, not followed.
	origin.override["cell-st/"+delegated] = &foghornfederationpb.PrepareArtifactResponse{RedirectClusterId: "cell-xx"}
	if r := command(delegated, tenant, "cell-eu", 8192, "v4"); r.GetHandled() || r.GetError() == "" {
		t.Fatalf("chained redirect = %+v, want an error", r)
	}
	delete(origin.override, "cell-st/"+delegated)

	// The newest replace's command still acts.
	if r := command(chapter, tenant, "cell-eu", 1004936, "v3"); !r.GetHandled() {
		t.Fatalf("newest command = %+v, want handled", r)
	}
	if got := drops[len(drops)-1]; got != (toldDrop{chapter, tenant, "v3", 1004936}) {
		t.Fatalf("newest drop = %+v, want v3", got)
	}
}
