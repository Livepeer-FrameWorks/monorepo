package grpc

import (
	"context"
	"sync"
	"testing"
	"time"

	"frameworks/api_balancing/internal/control"
	"frameworks/api_balancing/internal/database/foghorndb"
	"frameworks/api_balancing/internal/federation"

	foghornfederationpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn_federation"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// An operator repair or restore that replaces media tells the peer cells as
// well as this cell's nodes, with the version it published: an edge of another
// cell relays the media from this cell's storage and keeps the previous
// version until its own cell tells it to drop it.
func TestReplacedMediaTellsThePeerCells(t *testing.T) {
	type told struct {
		tenant, hash, version string
		size                  uint64
	}
	got := make(chan told, 1)
	control.SetReplacedVersionPeerNotifier(func(_ context.Context, tenantID, hash string, size uint64, objectVersion string) bool {
		got <- told{tenantID, hash, objectVersion, size}
		return true
	}, nil)
	t.Cleanup(func() { control.SetReplacedVersionPeerNotifier(nil, nil) })

	replaceNodeArtifactVersion(context.Background(), "replacedhash0000000000000000001", "tenant-a", 1004936, "v2")

	select {
	case g := <-got:
		if g != (told{"tenant-a", "replacedhash0000000000000000001", "v2", 1004936}) {
			t.Fatalf("peer cells told of %+v, want replacedhash0000000000000000001 of tenant-a at 1004936 bytes, version v2", g)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the peer cells were not told that the media was replaced")
	}
}

// peerNotices is an in-memory peer notice ledger with the SQL's rules: a
// notice is keyed by artifact and peer, an answer settles only the version it
// is about, and a pending notice is listed for a retell.
type peerNotices struct {
	mu   sync.Mutex
	rows map[string]*foghorndb.ListReplacedVersionPeerNoticesToRetellRow
	errs map[string]string
}

func (p *peerNotices) RecordReplacedVersionPeerNotice(_ context.Context, arg foghorndb.RecordReplacedVersionPeerNoticeParams) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rows == nil {
		p.rows, p.errs = map[string]*foghorndb.ListReplacedVersionPeerNoticesToRetellRow{}, map[string]string{}
	}
	key := arg.ArtifactHash + "/" + arg.PeerClusterID
	row := p.rows[key]
	if row != nil && arg.CurrentObjectVersion == "" && row.CurrentObjectVersion != "" && row.CurrentSizeBytes == arg.CurrentSizeBytes {
		return 0, nil
	}
	if row == nil || row.CurrentSizeBytes != arg.CurrentSizeBytes || row.CurrentObjectVersion != arg.CurrentObjectVersion {
		row = &foghorndb.ListReplacedVersionPeerNoticesToRetellRow{ArtifactHash: arg.ArtifactHash, PeerClusterID: arg.PeerClusterID, TenantID: arg.TenantID}
		p.rows[key] = row
	}
	row.CurrentSizeBytes, row.CurrentObjectVersion = arg.CurrentSizeBytes, arg.CurrentObjectVersion
	row.TellCount++
	p.errs[key] = "pending"
	return 1, nil
}

func (p *peerNotices) RetellReplacedVersionPeerNotice(_ context.Context, arg foghorndb.RetellReplacedVersionPeerNoticeParams) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := arg.ArtifactHash + "/" + arg.PeerClusterID
	row := p.rows[key]
	if row == nil || p.errs[key] == "" || row.CurrentSizeBytes != arg.CurrentSizeBytes || row.CurrentObjectVersion != arg.CurrentObjectVersion {
		return 0, nil
	}
	row.TellCount++
	return 1, nil
}

func (p *peerNotices) RecordReplacedVersionPeerAnswer(_ context.Context, arg foghorndb.RecordReplacedVersionPeerAnswerParams) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	key := arg.ArtifactHash + "/" + arg.PeerClusterID
	row := p.rows[key]
	if row == nil || row.CurrentSizeBytes != arg.CurrentSizeBytes || row.CurrentObjectVersion != arg.CurrentObjectVersion {
		return 0, nil
	}
	p.errs[key] = arg.LastError
	return 1, nil
}

func (p *peerNotices) ListReplacedVersionPeerNoticesToRetell(context.Context, foghorndb.ListReplacedVersionPeerNoticesToRetellParams) ([]foghorndb.ListReplacedVersionPeerNoticesToRetellRow, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []foghorndb.ListReplacedVersionPeerNoticesToRetellRow
	for key, row := range p.rows {
		if p.errs[key] != "" {
			out = append(out, *row)
		}
	}
	return out, nil
}

func (p *peerNotices) pending(hash, peer string) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.errs[hash+"/"+peer]
	return e, ok && e != ""
}

// Every peer cell, and not this cell, gets the replaced-version command with
// the version and this cell as its sender, and its answer settles the notice.
func TestTellPeersOfReplacedVersionSendsTheVersionToEveryPeer(t *testing.T) {
	srv := &FoghornGRPCServer{logger: newTestFoghornLogger(), clusterID: "cell-eu"}
	fed := &recordingPeers{answers: map[string]peerAnswer{"cell-us": {handled: true}}}
	notices := &peerNotices{}
	srv.federationClient, srv.replacedVersionPeerStore = fed, notices
	srv.peerManager = &mockPeerResolver{peers: map[string]string{"cell-us": "foghorn.us:18019", "cell-eu": "foghorn.eu:18019"}}

	srv.TellPeersOfReplacedVersion(context.Background(), "tenant-a", "replacedhash0000000000000000001", 1004936, "v2")

	calls := fed.sent()
	if len(calls) != 1 {
		t.Fatalf("peer commands sent = %+v, want one to cell-us", calls)
	}
	c := calls[0]
	if c.peer != "cell-us" || c.req.GetCommand() != federation.ReplacedArtifactVersionCommand ||
		c.req.GetArtifactHash() != "replacedhash0000000000000000001" || c.req.GetTenantId() != "tenant-a" ||
		c.req.GetCurrentSizeBytes() != 1004936 || c.req.GetCurrentObjectVersion() != "v2" || c.req.GetSenderClusterId() != "cell-eu" {
		t.Fatalf("peer command = %+v to %s, want %s of the hash for tenant-a at 1004936 bytes, v2, from cell-eu", c.req, c.peer, federation.ReplacedArtifactVersionCommand)
	}
	if e, pending := notices.pending("replacedhash0000000000000000001", "cell-us"); pending {
		t.Fatalf("notice to cell-us still pending (%q) after it answered", e)
	}
}

// A peer that runs an older Foghorn does not know the command: it answers an
// unknown command with InvalidArgument, and a peer without the RPC answers
// Unimplemented. The replace on this cell stands, the notice stays pending and
// the retell sends it again until the peer, upgraded, answers it.
func TestPeerWithoutTheCommandIsToldAgainUntilItAnswers(t *testing.T) {
	for name, refusal := range map[string]error{
		"unknown command": status.Error(codes.InvalidArgument, "unknown command: "+federation.ReplacedArtifactVersionCommand),
		"unimplemented":   status.Error(codes.Unimplemented, "unknown method ForwardArtifactCommand"),
	} {
		t.Run(name, func(t *testing.T) {
			srv := &FoghornGRPCServer{logger: newTestFoghornLogger(), clusterID: "cell-eu"}
			fed := &recordingPeers{answers: map[string]peerAnswer{"cell-us": {err: refusal}}}
			notices := &peerNotices{}
			srv.federationClient, srv.replacedVersionPeerStore = fed, notices
			srv.peerManager = &mockPeerResolver{peers: map[string]string{"cell-us": "foghorn.us:18019"}}

			srv.TellPeersOfReplacedVersion(context.Background(), "tenant-a", "replacedhash0000000000000000001", 1004936, "v2")
			if _, pending := notices.pending("replacedhash0000000000000000001", "cell-us"); !pending {
				t.Fatal("the notice to a peer that refused the command was settled")
			}
			if n := srv.RetellReplacedVersionPeers(context.Background()); n != 1 {
				t.Fatalf("retold %d notices, want the pending one", n)
			}
			if _, pending := notices.pending("replacedhash0000000000000000001", "cell-us"); !pending {
				t.Fatal("the retold notice was settled by another refusal")
			}

			fed.answer("cell-us", peerAnswer{handled: true})
			if n := srv.RetellReplacedVersionPeers(context.Background()); n != 1 {
				t.Fatalf("retold %d notices after the upgrade, want 1", n)
			}
			if e, pending := notices.pending("replacedhash0000000000000000001", "cell-us"); pending {
				t.Fatalf("notice still pending (%q) after the upgraded peer answered", e)
			}
			if got := len(fed.sent()); got != 3 {
				t.Fatalf("commands sent = %d, want the first telling and two retells", got)
			}
		})
	}
}

// Two replaces in quick succession: the answer to the first one's notice does
// not settle the second's, which is the one the peer must act on.
func TestAnswerToAnOlderReplaceLeavesTheNewerNoticePending(t *testing.T) {
	notices := &peerNotices{}
	ctx := context.Background()
	for _, v := range []string{"v2", "v3"} {
		if _, err := notices.RecordReplacedVersionPeerNotice(ctx, foghorndb.RecordReplacedVersionPeerNoticeParams{
			ArtifactHash: "h", PeerClusterID: "cell-us", TenantID: "tenant-a", CurrentSizeBytes: 10, CurrentObjectVersion: v,
		}); err != nil {
			t.Fatal(err)
		}
	}
	srv := &FoghornGRPCServer{logger: newTestFoghornLogger(), clusterID: "cell-eu", replacedVersionPeerStore: notices}
	srv.federationClient = &recordingPeers{answers: map[string]peerAnswer{"cell-us": {handled: true}}}
	srv.peerManager = &mockPeerResolver{peers: map[string]string{"cell-us": "foghorn.us:18019"}}
	srv.sendReplacedVersionNotices(ctx, []replacedVersionNotice{{peer: "cell-us", addr: "foghorn.us:18019", tenantID: "tenant-a", hash: "h", size: 10, objectVersion: "v2"}})
	if _, pending := notices.pending("h", "cell-us"); !pending {
		t.Fatal("the answer to the v2 notice settled the newer v3 notice")
	}
}

type peerAnswer struct {
	handled bool
	err     error
}

type sentCommand struct {
	peer string
	req  *foghornfederationpb.ForwardArtifactCommandRequest
}

// recordingPeers answers ForwardArtifactCommand per peer and records each call;
// it is safe for the parallel sends.
type recordingPeers struct {
	mockFedRPC
	mu      sync.Mutex
	answers map[string]peerAnswer
	calls   []sentCommand
}

func (r *recordingPeers) ForwardArtifactCommand(_ context.Context, clusterID, _ string, req *foghornfederationpb.ForwardArtifactCommandRequest) (*foghornfederationpb.ForwardArtifactCommandResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, sentCommand{peer: clusterID, req: req})
	a := r.answers[clusterID]
	if a.err != nil {
		return nil, a.err
	}
	return &foghornfederationpb.ForwardArtifactCommandResponse{Handled: a.handled}, nil
}

func (r *recordingPeers) answer(peer string, a peerAnswer) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answers[peer] = a
}

func (r *recordingPeers) sent() []sentCommand {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]sentCommand(nil), r.calls...)
}

// noticePeers is a peer resolver whose live peer map is empty, as on a
// replica that just started or lost leadership, while Quartermaster's peer
// set names the peers.
type noticePeers struct {
	mockPeerResolver
	notice map[string]string
	known  bool
}

func (n *noticePeers) NoticePeers() (map[string]string, bool) { return n.notice, n.known }

// A replace while the live peer map is empty (a replica that just started or
// lost leadership) still reaches the peers Quartermaster names.
func TestReplaceWhileThePeerMapIsEmptyStillReachesThePeers(t *testing.T) {
	srv := &FoghornGRPCServer{logger: newTestFoghornLogger(), clusterID: "cell-eu"}
	fed := &recordingPeers{answers: map[string]peerAnswer{"cell-us": {handled: true}}}
	resolver := &noticePeers{mockPeerResolver: mockPeerResolver{peers: map[string]string{}},
		notice: map[string]string{"cell-us": "foghorn.us:18019"}, known: true}
	srv.federationClient, srv.replacedVersionPeerStore, srv.peerManager = fed, &peerNotices{}, resolver

	srv.TellPeersOfReplacedVersion(context.Background(), "tenant-a", "replacedhash0000000000000000001", 10, "v2")
	if calls := fed.sent(); len(calls) != 1 || calls[0].peer != "cell-us" {
		t.Fatalf("sent %+v, want cell-us from Quartermaster's peer set although the live map is empty", calls)
	}
}

// While no peer set is known at all, nothing is recorded or sent and the
// caller is told to try again, so the replace is not taken for one in a cell
// without peers.
func TestReplaceWithoutAKnownPeerSetIsToldAgainLater(t *testing.T) {
	srv := &FoghornGRPCServer{logger: newTestFoghornLogger(), clusterID: "cell-eu"}
	fed := &recordingPeers{answers: map[string]peerAnswer{}}
	notices := &peerNotices{}
	srv.federationClient, srv.replacedVersionPeerStore = fed, notices
	srv.peerManager = &noticePeers{mockPeerResolver: mockPeerResolver{peers: map[string]string{}}}

	if srv.TellPeersOfReplacedVersion(context.Background(), "tenant-a", "replacedhash0000000000000000001", 10, "v2") {
		t.Fatal("reported the peers told while no peer set is known")
	}
	if len(fed.sent()) != 0 || len(notices.rows) != 0 {
		t.Fatalf("sent %v and recorded %v without a known peer set", fed.sent(), notices.rows)
	}
}

// A replica that does not know where a peer is leaves its pending notice
// alone: recording a telling there would move the backoff of the replica that
// can reach the peer.
func TestRetellWithoutThePeerAddressRecordsNothing(t *testing.T) {
	notices := &peerNotices{}
	if _, err := notices.RecordReplacedVersionPeerNotice(context.Background(), foghorndb.RecordReplacedVersionPeerNoticeParams{
		ArtifactHash: "h", PeerClusterID: "cell-us", TenantID: "tenant-a", CurrentSizeBytes: 10, CurrentObjectVersion: "v2",
	}); err != nil {
		t.Fatal(err)
	}
	srv := &FoghornGRPCServer{logger: newTestFoghornLogger(), clusterID: "cell-eu", replacedVersionPeerStore: notices}
	fed := &recordingPeers{answers: map[string]peerAnswer{}}
	srv.federationClient, srv.peerManager = fed, &mockPeerResolver{peers: map[string]string{}}

	srv.RetellReplacedVersionPeers(context.Background())
	if row := notices.rows["h/cell-us"]; row.TellCount != 1 {
		t.Fatalf("tell count = %d after a retell on a replica without the peer's address, want 1", row.TellCount)
	}
	if len(fed.sent()) != 0 {
		t.Fatalf("sent %v without an address", fed.sent())
	}
}

// overtakingNotices records a newer notice right after the retell listed the
// pending ones, as another replica's replace would.
type overtakingNotices struct {
	*peerNotices
}

func (o overtakingNotices) ListReplacedVersionPeerNoticesToRetell(ctx context.Context, arg foghorndb.ListReplacedVersionPeerNoticesToRetellParams) ([]foghorndb.ListReplacedVersionPeerNoticesToRetellRow, error) {
	rows, err := o.peerNotices.ListReplacedVersionPeerNoticesToRetell(ctx, arg)
	if _, recErr := o.RecordReplacedVersionPeerNotice(ctx, foghorndb.RecordReplacedVersionPeerNoticeParams{
		ArtifactHash: "h", PeerClusterID: "cell-us", TenantID: "tenant-a", CurrentSizeBytes: 20, CurrentObjectVersion: "v3",
	}); recErr != nil {
		return nil, recErr
	}
	return rows, err
}

// A retell listed before another replica recorded a newer replace sends
// nothing and leaves the newer notice in place: writing the listed version
// back would put an older version on the row, which, at another size, the
// retell would never list again.
func TestRetellOfAnOvertakenNoticeSendsNothing(t *testing.T) {
	notices := &peerNotices{}
	if _, err := notices.RecordReplacedVersionPeerNotice(context.Background(), foghorndb.RecordReplacedVersionPeerNoticeParams{
		ArtifactHash: "h", PeerClusterID: "cell-us", TenantID: "tenant-a", CurrentSizeBytes: 10, CurrentObjectVersion: "v2",
	}); err != nil {
		t.Fatal(err)
	}
	srv := &FoghornGRPCServer{logger: newTestFoghornLogger(), clusterID: "cell-eu", replacedVersionPeerStore: overtakingNotices{notices}}
	fed := &recordingPeers{answers: map[string]peerAnswer{"cell-us": {handled: true}}}
	srv.federationClient, srv.peerManager = fed, &mockPeerResolver{peers: map[string]string{"cell-us": "foghorn.us:18019"}}

	srv.RetellReplacedVersionPeers(context.Background())
	if calls := fed.sent(); len(calls) != 0 {
		t.Fatalf("sent %+v, want nothing for a notice a newer replace overtook", calls)
	}
	if row := notices.rows["h/cell-us"]; row.CurrentObjectVersion != "v3" || row.CurrentSizeBytes != 20 {
		t.Fatalf("row = %+v, want the newer v3 at 20 bytes left alone", row)
	}
	if _, pending := notices.pending("h", "cell-us"); !pending {
		t.Fatal("the newer notice was settled")
	}
}

// The immediate notice of a chapter finalized again names no stored object;
// it does not replace a notice of the same size that names one, and nothing
// is sent for it.
func TestUnversionedNoticeKeepsAVersionedOneOfTheSameSize(t *testing.T) {
	notices := &peerNotices{}
	if _, err := notices.RecordReplacedVersionPeerNotice(context.Background(), foghorndb.RecordReplacedVersionPeerNoticeParams{
		ArtifactHash: "h", PeerClusterID: "cell-us", TenantID: "tenant-a", CurrentSizeBytes: 10, CurrentObjectVersion: "v2",
	}); err != nil {
		t.Fatal(err)
	}
	srv := &FoghornGRPCServer{logger: newTestFoghornLogger(), clusterID: "cell-eu", replacedVersionPeerStore: notices}
	fed := &recordingPeers{answers: map[string]peerAnswer{"cell-us": {handled: true}}}
	srv.federationClient, srv.peerManager = fed, &mockPeerResolver{peers: map[string]string{"cell-us": "foghorn.us:18019"}}

	srv.TellPeersOfReplacedVersion(context.Background(), "tenant-a", "h", 10, "")
	if calls := fed.sent(); len(calls) != 0 {
		t.Fatalf("sent %+v, want nothing for the unversioned notice", calls)
	}
	if row := notices.rows["h/cell-us"]; row.CurrentObjectVersion != "v2" {
		t.Fatalf("row = %+v, want v2 kept", row)
	}
}
