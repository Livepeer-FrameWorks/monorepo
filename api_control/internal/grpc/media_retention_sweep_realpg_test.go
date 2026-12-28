//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"net"
	"sync"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"

	foghornclient "github.com/Livepeer-FrameWorks/monorepo/pkg/clients/foghorn"
	clusterpeerpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/cluster_peer"
	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	purserpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/purser"
	sharedpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/shared"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/restream"
	"github.com/sirupsen/logrus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	retentionTenant = "10000000-0000-4000-8000-000000000021"
	retentionUser   = "20000000-0000-4000-8000-000000000021"
	retentionStream = "30000000-0000-4000-8000-000000000021"
)

// retentionCell is a media cell that records the overrides it was asked for and
// the assets it was asked to create.
type retentionCell struct {
	foghornpb.UnimplementedDVRControlServiceServer
	foghornpb.UnimplementedClipControlServiceServer
	foghornpb.UnimplementedVodControlServiceServer
	mu        sync.Mutex
	endedAt   map[string]time.Time
	down      bool
	overrides map[string]*foghornpb.OverrideArtifactRetentionRequest
	attempts  int
	clip      *sharedpb.CreateClipRequest
	upload    *sharedpb.CreateVodUploadRequest
	imported  *sharedpb.ImportVodAssetRequest
}

func (c *retentionCell) OverrideArtifactRetention(_ context.Context, req *foghornpb.OverrideArtifactRetentionRequest) (*foghornpb.OverrideArtifactRetentionResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.attempts++
	if c.down {
		return nil, status.Error(codes.Unavailable, "cell unreachable")
	}
	resp := &foghornpb.OverrideArtifactRetentionResponse{Applied: true, RetentionUntil: req.GetRetentionUntil()}
	if req.GetAnchorToEndedAt() && req.GetRetentionDays() > 0 {
		ended, ok := c.endedAt[req.GetDvrHash()]
		if !ok {
			return nil, status.Error(codes.FailedPrecondition, "missing ended_at")
		}
		resp.RetentionUntil = timestamppb.New(ended.Add(time.Duration(req.GetRetentionDays()) * 24 * time.Hour))
	}
	c.overrides[req.GetDvrHash()] = req
	return resp, nil
}

func (c *retentionCell) CreateClip(_ context.Context, req *sharedpb.CreateClipRequest) (*sharedpb.CreateClipResponse, error) {
	c.clip = req
	return &sharedpb.CreateClipResponse{ClipHash: req.GetClipHash(), EffectiveStartMs: 1000, EffectiveDurationMs: 2000}, nil
}

func (c *retentionCell) CreateVodUpload(_ context.Context, req *sharedpb.CreateVodUploadRequest) (*sharedpb.CreateVodUploadResponse, error) {
	c.upload = req
	return &sharedpb.CreateVodUploadResponse{ArtifactHash: req.GetVodHash()}, nil
}

func (c *retentionCell) ImportVodAsset(_ context.Context, req *sharedpb.ImportVodAssetRequest) (*sharedpb.ImportVodAssetResponse, error) {
	c.imported = req
	return &sharedpb.ImportVodAssetResponse{Asset: &sharedpb.VodAssetInfo{ArtifactHash: req.GetVodHash()}}, nil
}

type retentionFixture struct {
	t       *testing.T
	db      *sql.DB
	s       *CommodoreServer
	cells   map[string]*retentionCell
	planCap int32
	billing error
}

func newRetentionFixture(t *testing.T) *retentionFixture {
	t.Helper()
	f := &retentionFixture{t: t, db: startCommodoreRealPG(t), cells: map[string]*retentionCell{}}
	purser := ladderPurser(t, ladderTier(true))
	purser.billingStatus = func(context.Context, *purserpb.GetTenantBillingStatusRequest) (*purserpb.GetTenantBillingStatusResponse, error) {
		if f.billing != nil {
			return nil, f.billing
		}
		return &purserpb.GetTenantBillingStatusResponse{BillingModel: "postpaid", RecordingRetentionDays: f.planCap}, nil
	}
	f.s = &CommodoreServer{db: f.db, logger: logrus.New(), purserClient: startPurserEntitlementFake(t, purser), streamAdmissionBilling: trustBilling{}}
	f.s.importDestinationPolicy = restream.PublicDestinationPolicy()
	f.s.importDestinationPolicy.LookupIP = func(context.Context, string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	route := &clusterRoute{clusterID: "cell-a", resolvedAt: time.Now(), admissionResolvedAt: time.Now()}
	for _, id := range []string{"cell-a", "cell-b"} {
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		cell := &retentionCell{overrides: map[string]*foghornpb.OverrideArtifactRetentionRequest{}, endedAt: map[string]time.Time{}}
		f.cells[id] = cell
		rpc := grpc.NewServer()
		foghornpb.RegisterDVRControlServiceServer(rpc, cell)
		foghornpb.RegisterClipControlServiceServer(rpc, cell)
		foghornpb.RegisterVodControlServiceServer(rpc, cell)
		go func() { _ = rpc.Serve(listener) }()
		t.Cleanup(rpc.Stop)
		if id == route.clusterID {
			route.foghornAddr = listener.Addr().String()
			continue
		}
		route.clusterPeers = append(route.clusterPeers, &clusterpeerpb.TenantClusterPeer{ClusterId: id, FoghornGrpcAddr: listener.Addr().String()})
	}
	pool := foghornclient.NewPool(foghornclient.PoolConfig{AllowInsecure: true, Timeout: time.Second, Logger: logrus.New()})
	t.Cleanup(func() { _ = pool.Close() })
	f.s.foghornPool, f.s.routeCacheTTL, f.s.routeCache = pool, time.Hour, map[string]*clusterRoute{retentionTenant: route}
	f.exec(`INSERT INTO commodore.streams (id, tenant_id, user_id, stream_key, playback_id, internal_name, title)
		VALUES ($1, $2, $3, 'key', 'playback', 'live+retention', 'Retention')`, retentionStream, retentionTenant, retentionUser)
	return f
}

func (f *retentionFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.db.ExecContext(f.t.Context(), query, args...); err != nil {
		f.t.Fatalf("%v\n%s", err, query)
	}
}

func (f *retentionFixture) accountPolicy(column string, days int, age time.Duration) {
	f.t.Helper()
	f.exec(`INSERT INTO commodore.tenant_media_retention_policies (tenant_id, `+column+`, updated_at) VALUES ($1, $2, $3)`,
		retentionTenant, days, time.Now().UTC().Add(-age))
}

var retentionTables = map[string][2]string{
	"dvr": {"dvr_recordings", "dvr_hash"}, "clip": {"clips", "clip_hash"}, "vod": {"vod_assets", "vod_hash"},
}

// asset inserts a finished asset the way a release without the recorded choice
// left it; set names further columns.
func (f *retentionFixture) asset(kind, hash, cell string, created time.Time, until any, set string) {
	f.t.Helper()
	var columns, values string
	switch kind {
	case "dvr":
		columns, values = ", stream_id, stream_internal_name", ", '"+retentionStream+"', 'live+retention'"
	case "clip":
		columns, values = ", stream_id, start_time, duration", ", '"+retentionStream+"', 1, 2"
	default:
		columns, values = ", filename", ", 'a.mp4'"
	}
	f.exec(`INSERT INTO commodore.`+retentionTables[kind][0]+` (tenant_id, user_id, `+retentionTables[kind][1]+`, internal_name, playback_id,
		origin_cluster_id, lifecycle_status, created_at, retention_until`+columns+`)
		VALUES ($1, $2, $3::text, 'i-' || $3::text, 'p-' || $3::text, $4, 'completed', $5, $6`+values+`)`,
		retentionTenant, retentionUser, hash, cell, created.UTC(), until)
	if set != "" {
		f.exec(`UPDATE commodore.`+retentionTables[kind][0]+` SET `+set+` WHERE `+retentionTables[kind][1]+` = $1`, hash)
	}
}

type retentionRow struct {
	until, settled sql.NullTime
	days           sql.NullInt32
	unresolved     bool
	source         string
}

func (f *retentionFixture) row(kind, hash string) (r retentionRow) {
	f.t.Helper()
	if err := f.db.QueryRowContext(f.t.Context(), `SELECT retention_until, retention_settled_at, retention_choice_days, retention_unresolved, COALESCE(retention_source, '')
		FROM commodore.`+retentionTables[kind][0]+` WHERE tenant_id = $1 AND `+retentionTables[kind][1]+` = $2`, retentionTenant, hash).
		Scan(&r.until, &r.settled, &r.days, &r.unresolved, &r.source); err != nil {
		f.t.Fatal(err)
	}
	return r
}

func sameHorizon(got sql.NullTime, want *time.Time) bool {
	if want == nil || !got.Valid {
		return want == nil && !got.Valid
	}
	return got.Time.Sub(*want).Abs() < time.Minute
}

// Assets are created while billing is down. They carry no expiry, say that
// their retention is unknown, and get the customer's choice once billing answers.
func TestAssetsCreatedWithoutBillingAreSettledLater_RealPG(t *testing.T) {
	f := newRetentionFixture(t)
	f.accountPolicy("default_vod_retention_days", 60, time.Hour)
	f.exec(`UPDATE commodore.tenant_media_retention_policies SET default_clip_retention_days = 0, default_dvr_retention_days = 90`)
	f.billing = status.Error(codes.Unavailable, "billing temporarily unavailable")
	cell, ctx := f.cells["cell-a"], ctxAs(retentionUser, retentionTenant, "owner")

	if _, err := f.s.CreateClip(ctx, &sharedpb.CreateClipRequest{
		StreamId: proto.String(retentionStream), Mode: sharedpb.ClipMode_CLIP_MODE_RELATIVE, StartMs: proto.Int64(10), StopMs: proto.Int64(14),
	}); err != nil {
		t.Fatalf("clip: %v", err)
	}
	if _, err := f.s.CreateVodUpload(ctx, &sharedpb.CreateVodUploadRequest{Filename: "talk.mp4", SizeBytes: 100, KeepOriginal: proto.Bool(true), TranscodeLadder: "standard"}); err != nil {
		t.Fatalf("upload: %v", err)
	}
	if _, err := f.s.ImportVodAsset(ctx, &sharedpb.ImportVodAssetRequest{SourceUrl: "https://import.example/video.mp4", TranscodeLadder: "standard"}); err != nil {
		t.Fatalf("import: %v", err)
	}
	made := []struct {
		kind, hash string
		sentDays   *int32
		want       int32
	}{
		{"clip", cell.clip.GetClipHash(), cell.clip.RetentionDays, 0},
		{"vod", cell.upload.GetVodHash(), cell.upload.RetentionDays, 60},
		{"vod", cell.imported.GetVodHash(), cell.imported.RetentionDays, 60},
	}
	for _, asset := range made {
		if asset.sentDays == nil || *asset.sentDays != 0 {
			t.Errorf("%s %s: cell was given %v days, want 0 (no expiry)", asset.kind, asset.hash, describeDays(asset.sentDays))
		}
		if row := f.row(asset.kind, asset.hash); !row.unresolved || row.until.Valid || row.days.Valid || row.settled.Valid {
			t.Errorf("%s %s: %+v, want an unknown retention without expiry", asset.kind, asset.hash, row)
		}
		f.exec(`UPDATE commodore.` + retentionTables[asset.kind][0] + ` SET lifecycle_status = 'ready'`)
	}

	f.s.sweepRetentionOnce(t.Context())
	if cell.attempts != 0 {
		t.Fatalf("%d overrides while the plan is unknown, want none", cell.attempts)
	}
	f.billing = nil
	f.s.sweepRetentionOnce(t.Context())
	for _, asset := range made {
		var want *time.Time
		if asset.want > 0 {
			want = new(time.Now().Add(time.Duration(asset.want) * 24 * time.Hour))
		}
		row := f.row(asset.kind, asset.hash)
		if row.unresolved || !row.settled.Valid || row.days.Int32 != asset.want || !sameHorizon(row.until, want) || cell.overrides[asset.hash] == nil {
			t.Errorf("%s %s settled as %+v (override %v), want %d days", asset.kind, asset.hash, row, cell.overrides[asset.hash], asset.want)
		}
	}
}

// A clip expires on the date its creator names; only the plan limits it.
func TestClipExpiresOnTheRequestedDate_RealPG(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	day := 24 * time.Hour
	for name, tc := range map[string]struct {
		account int
		plan    int32
		billing error
		ask     time.Duration
		want    time.Duration
		settled time.Duration
	}{
		"later than the account default":        {account: 7, ask: 45 * day, want: 45 * day},
		"sooner than the account default":       {account: 0, ask: 36 * time.Hour, want: 36 * time.Hour},
		"held to the plan":                      {plan: 10, ask: 45 * day, want: 10 * day},
		"held to the plan once billing answers": {plan: 10, billing: status.Error(codes.Unavailable, "down"), ask: 45 * day, want: 45 * day, settled: 10 * day},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRetentionFixture(t)
			f.accountPolicy("default_clip_retention_days", tc.account, time.Hour)
			f.planCap, f.billing = tc.plan, tc.billing
			if _, err := f.s.CreateClip(ctxAs(retentionUser, retentionTenant, "owner"), &sharedpb.CreateClipRequest{
				StreamId: proto.String(retentionStream), Mode: sharedpb.ClipMode_CLIP_MODE_RELATIVE, StartMs: proto.Int64(10), StopMs: proto.Int64(14),
				ExpiresAt: proto.Int64(now.Add(tc.ask).Unix()),
			}); err != nil {
				t.Fatal(err)
			}
			sent, want := f.cells["cell-a"].clip, now.Add(tc.want)
			if got := time.Unix(sent.GetExpiresAt(), 0); got.Sub(want).Abs() > time.Minute || sent.GetRetentionDays() < int32(tc.want/day) || sent.GetRetentionDays() > int32(tc.want/day)+1 {
				t.Errorf("cell was given %s and %d days, want %s", got, sent.GetRetentionDays(), want)
			}
			row := f.row("clip", sent.GetClipHash())
			if !sameHorizon(row.until, &want) || row.source != retentionSourceAsset || row.unresolved != (tc.billing != nil) {
				t.Errorf("catalog has %+v, want the asset's own date %s", row, want)
			}
			if tc.settled == 0 {
				return
			}
			f.billing = nil
			f.exec(`UPDATE commodore.clips SET lifecycle_status = 'ready'`)
			f.s.sweepRetentionOnce(t.Context())
			settled := now.Add(tc.settled)
			if row = f.row("clip", sent.GetClipHash()); !sameHorizon(row.until, &settled) || row.unresolved || row.source != retentionSourceAsset {
				t.Errorf("settled as %+v, want %s", row, settled)
			}
		})
	}
	t.Run("a past date is refused", func(t *testing.T) {
		f := newRetentionFixture(t)
		_, err := f.s.CreateClip(ctxAs(retentionUser, retentionTenant, "owner"), &sharedpb.CreateClipRequest{
			StreamId: proto.String(retentionStream), Mode: sharedpb.ClipMode_CLIP_MODE_RELATIVE, StartMs: proto.Int64(10), StopMs: proto.Int64(14),
			ExpiresAt: proto.Int64(now.Add(-time.Hour).Unix()),
		})
		if status.Code(err) != codes.InvalidArgument || f.cells["cell-a"].clip != nil {
			t.Fatalf("CreateClip = %v, want InvalidArgument before the cell is asked", err)
		}
	})
}

// The sweep gives finished assets the customer's choice in whichever cell holds
// them, and leaves a longer or a deliberate retention alone.
func TestRetentionSweepAppliesTheCustomersChoice_RealPG(t *testing.T) {
	day := 24 * time.Hour
	created := time.Now().Add(-10 * day).Truncate(time.Second)
	ended := created.Add(2 * time.Hour)
	at := func(d time.Duration) *time.Time { return new(ended.Add(d)) }
	const twoHours = "duration = 7200000"
	for name, tc := range map[string]struct {
		kind         string
		dvr, clip    any
		stream       any
		policyAge    time.Duration
		plan         int32
		until        *time.Time
		set          string
		endedUnknown bool
		want         *time.Time
		push         bool
	}{
		"recording of an account that keeps forever": {kind: "dvr", dvr: 0, until: at(30 * day), set: twoHours, push: true},
		"recording of an account with ninety days":   {kind: "dvr", dvr: 90, until: at(30 * day), set: twoHours, want: at(90 * day), push: true},
		"stream override comes first":                {kind: "dvr", dvr: 90, stream: 0, until: at(30 * day), set: twoHours, push: true},
		"plan cap bounds keep forever":               {kind: "dvr", dvr: 0, plan: 60, until: at(30 * day), set: twoHours, want: at(60 * day), push: true},
		"recording whose cell has no end time":       {kind: "dvr", dvr: 90, until: at(30 * day), set: twoHours, endedUnknown: true, want: at(90 * day), push: true},
		"a longer recording is not shortened":        {kind: "dvr", dvr: 7, until: at(30 * day), set: twoHours, want: at(30 * day)},
		"a kept recording is not shortened":          {kind: "dvr", dvr: 7, set: twoHours},
		"the customer's own date stays":              {kind: "dvr", dvr: 0, until: at(12 * day), set: "retention_source = 'per_asset_override', retention_override_until = retention_until", want: at(12 * day)},
		"the customer's own date is restored":        {kind: "dvr", dvr: 0, until: at(12 * day), set: "retention_source = 'per_asset_override', retention_override_until = retention_until + INTERVAL '8 days'", want: at(20 * day), push: true},
		"an unknown retention is replaced":           {kind: "dvr", dvr: 20, set: twoHours + ", retention_unresolved = TRUE", want: at(20 * day), push: true},
		"an unknown retention may get shorter":       {kind: "dvr", dvr: 15, until: at(30 * day), set: twoHours + ", retention_unresolved = TRUE", want: at(15 * day), push: true},
		"clip with the substitute":                   {kind: "clip", clip: 0, policyAge: 20 * day, until: new(created.Add(30 * day)), push: true},
		"clip older than the account's choice":       {kind: "clip", clip: 0, policyAge: day, until: new(created.Add(30 * day)), want: new(created.Add(30 * day))},
		"clip with another date":                     {kind: "clip", clip: 0, policyAge: 20 * day, until: new(created.Add(14 * day)), want: new(created.Add(14 * day))},
		"upload with the substitute":                 {kind: "vod", until: new(created.Add(30 * day)), push: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRetentionFixture(t)
			f.planCap = tc.plan
			if tc.dvr != nil || tc.clip != nil {
				f.exec(`INSERT INTO commodore.tenant_media_retention_policies (tenant_id, default_dvr_retention_days, default_clip_retention_days, updated_at) VALUES ($1, $2, $3, $4)`,
					retentionTenant, tc.dvr, tc.clip, time.Now().UTC().Add(-tc.policyAge))
			}
			f.exec(`UPDATE commodore.streams SET dvr_retention_days_override = $1`, tc.stream)
			for id, cell := range f.cells {
				var until any
				if tc.until != nil {
					until = tc.until.UTC()
				}
				f.asset(tc.kind, "asset-"+id, id, created, until, tc.set)
				if !tc.endedUnknown {
					cell.endedAt["asset-"+id] = ended
				}
			}
			f.s.sweepRetentionOnce(t.Context())
			for id, cell := range f.cells {
				row := f.row(tc.kind, "asset-"+id)
				if !sameHorizon(row.until, tc.want) || !row.settled.Valid || row.unresolved {
					t.Errorf("%s: %+v, want settled until %v", id, row, tc.want)
				}
				if pushed := len(cell.overrides) == 1; pushed != tc.push {
					t.Errorf("%s: override sent = %t, want %t", id, pushed, tc.push)
				}
				cell.attempts = 0
			}
			f.s.sweepRetentionOnce(t.Context())
			for id, cell := range f.cells {
				if cell.attempts != 0 {
					t.Errorf("%s: a settled asset was pushed again", id)
				}
			}
		})
	}
}

// A cell that does not know the choice writes its own default when it finalizes
// a recording; its snapshot puts the recording back in the sweep.
func TestSnapshotShortOfTheChoiceReopensTheSweep_RealPG(t *testing.T) {
	f := newRetentionFixture(t)
	day := 24 * time.Hour
	created := time.Now().Add(-time.Hour).Truncate(time.Second)
	for _, tc := range []struct {
		name, set string
		until     *time.Time
		reopen    bool
	}{
		{"forever, cell expires it", "retention_choice_days = 0", new(created.Add(30 * day)), true},
		{"forever, cell keeps it", "retention_choice_days = 0", nil, false},
		{"ninety days, cell gives thirty", "retention_choice_days = 90", new(created.Add(30 * day)), true},
		{"thirty days, cell agrees", "retention_choice_days = 30", new(created.Add(30*day + time.Hour)), false},
		{"cell keeps it longer", "retention_choice_days = 7", new(created.Add(30 * day)), false},
		{"own date, cell falls short", "retention_source = 'per_asset_override', retention_override_until = created_at + INTERVAL '50 days'", new(created.Add(30 * day)), true},
	} {
		for kind := range retentionTables {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				const hash = "snapshot"
				f.exec(`DELETE FROM commodore.` + retentionTables[kind][0])
				f.asset(kind, hash, "cell-b", created, nil, tc.set+", retention_settled_at = NOW()")
				params := commodoredb.ApplyDVRCatalogSnapshotParams{
					TenantID: retentionTenant, AssetKey: hash, SourceRevision: 5,
					OriginClusterID: sql.NullString{String: "cell-b", Valid: true},
					DurationMs:      sql.NullInt64{Int64: 1000, Valid: true},
				}
				if tc.until != nil {
					params.RetentionUntilUnix = sql.NullInt64{Int64: tc.until.Unix(), Valid: true}
				}
				var err error
				queries := commodoredb.New(f.db)
				switch kind {
				case "dvr":
					_, err = queries.ApplyDVRCatalogSnapshot(t.Context(), params)
				case "clip":
					_, err = queries.ApplyClipCatalogSnapshot(t.Context(), commodoredb.ApplyClipCatalogSnapshotParams{TenantID: params.TenantID, AssetKey: hash, OriginClusterID: params.OriginClusterID, SourceRevision: 5, RetentionUntilUnix: params.RetentionUntilUnix})
				default:
					_, err = queries.ApplyVODCatalogSnapshot(t.Context(), commodoredb.ApplyVODCatalogSnapshotParams{TenantID: params.TenantID, AssetKey: hash, OriginClusterID: params.OriginClusterID, SourceRevision: 5, RetentionUntilUnix: params.RetentionUntilUnix})
				}
				if err != nil {
					t.Fatal(err)
				}
				if row := f.row(kind, hash); row.settled.Valid == tc.reopen {
					t.Errorf("%+v, want reopened = %t", row, tc.reopen)
				}
			})
		}
	}
}

// An unreachable cell does not hold up another.
func TestRetentionSweepPassesAnUnreachableCell_RealPG(t *testing.T) {
	f := newRetentionFixture(t)
	f.accountPolicy("default_dvr_retention_days", 0, time.Hour)
	created := time.Now().Add(-24 * time.Hour)
	for _, hash := range []string{"one", "two", "three"} {
		f.asset("dvr", hash+"-a", "cell-a", created, created.Add(30*24*time.Hour).UTC(), "")
		f.asset("dvr", hash+"-b", "cell-b", created, created.Add(30*24*time.Hour).UTC(), "")
	}
	f.cells["cell-a"].down = true
	f.s.sweepRetentionOnce(t.Context())
	if down, up := f.cells["cell-a"], f.cells["cell-b"]; len(up.overrides) != 3 || len(down.overrides) != 0 {
		t.Fatalf("reachable cell got %d overrides, unreachable %d; want 3 and 0", len(up.overrides), len(down.overrides))
	}
	if row := f.row("dvr", "one-a"); row.settled.Valid || !row.until.Valid {
		t.Fatalf("asset of the unreachable cell: %+v, want it unsettled", row)
	}
	f.cells["cell-a"].down = false
	f.s.sweepRetentionOnce(t.Context())
	if len(f.cells["cell-a"].overrides) != 3 {
		t.Fatalf("recovered cell got %d overrides, want 3", len(f.cells["cell-a"].overrides))
	}
}

func TestRetentionSweepLeavesAClosedAccount_RealPG(t *testing.T) {
	f := newRetentionFixture(t)
	created := time.Now().Add(-10 * 24 * time.Hour).Truncate(time.Second)
	f.accountPolicy("default_dvr_retention_days", 0, 20*24*time.Hour)
	f.exec(`UPDATE commodore.tenant_media_retention_policies SET default_clip_retention_days = 0, default_vod_retention_days = 0`)
	until := created.Add(30 * 24 * time.Hour).UTC()
	for _, kind := range []string{"dvr", "clip", "vod"} {
		f.asset(kind, "closed-"+kind, "cell-a", created, until, "retention_unresolved = TRUE")
	}
	f.exec(`INSERT INTO commodore.tenant_account_states (tenant_id, closed_at) VALUES ($1, NOW())`, retentionTenant)
	f.s.sweepRetentionOnce(t.Context())
	for _, kind := range []string{"dvr", "clip", "vod"} {
		if row := f.row(kind, "closed-"+kind); row.settled.Valid || !sameHorizon(row.until, &until) {
			t.Errorf("%s of a closed account was changed: %+v", kind, row)
		}
	}
	if n := f.cells["cell-a"].attempts; n != 0 {
		t.Errorf("the cell was asked %d times to change media of a closed account", n)
	}
}
