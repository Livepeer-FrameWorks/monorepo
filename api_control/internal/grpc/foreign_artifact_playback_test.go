package grpc

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/ctxkeys"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// Viewers of any tenant play an artifact by its hash. The previous gateway
// release looks the hash up with the viewer's token, this one with the service
// token. The viewer's token gets what playing needs and nothing else.
func TestHashLookupsForAForeignViewer(t *testing.T) {
	const owner, viewer = "tenant-owner", "tenant-viewer"
	for name, tc := range map[string]struct {
		query   string
		row     *sqlmock.Rows
		lookup  func(*CommodoreServer, context.Context) (proto.Message, error)
		reduced proto.Message
		missing proto.Message
	}{
		"ResolveClipHash": {
			query: "ResolveClipByHash",
			row: sqlmock.NewRows([]string{"tenant_id", "user_id", "stream_id", "title", "description", "start_time", "duration", "clip_mode", "stream_internal_name", "playback_id", "internal_name", "origin_cluster_id"}).
				AddRow(owner, "u", "s", "title", "description", int64(1), int64(2), "precise", "live", "pb", "internal", "cluster"),
			lookup: func(s *CommodoreServer, ctx context.Context) (proto.Message, error) {
				return s.ResolveClipHash(ctx, &commodorepb.ResolveClipHashRequest{ClipHash: "h"})
			},
			reduced: &commodorepb.ResolveClipHashResponse{Found: true, TenantId: owner, PlaybackId: "pb"},
			missing: &commodorepb.ResolveClipHashResponse{},
		},
		"ResolveDVRHash": {
			query: "ResolveDVRByHash",
			row: sqlmock.NewRows([]string{"tenant_id", "user_id", "stream_id", "stream_internal_name", "playback_id", "internal_name", "origin_cluster_id"}).
				AddRow(owner, "u", "s", "live", "pb", "internal", "cluster"),
			lookup: func(s *CommodoreServer, ctx context.Context) (proto.Message, error) {
				return s.ResolveDVRHash(ctx, &commodorepb.ResolveDVRHashRequest{DvrHash: "h"})
			},
			reduced: &commodorepb.ResolveDVRHashResponse{Found: true, TenantId: owner, PlaybackId: "pb"},
			missing: &commodorepb.ResolveDVRHashResponse{},
		},
		"ResolveVodHash": {
			query: "ResolveVODByHash",
			row: sqlmock.NewRows([]string{"tenant_id", "user_id", "filename", "title", "description", "playback_id", "internal_name", "origin_cluster_id", "content_type", "parent_stream_internal_name"}).
				AddRow(owner, "u", "file", "title", "description", "pb", "internal", "cluster", "vod", "live"),
			lookup: func(s *CommodoreServer, ctx context.Context) (proto.Message, error) {
				return s.ResolveVodHash(ctx, &commodorepb.ResolveVodHashRequest{VodHash: "h"})
			},
			reduced: &commodorepb.ResolveVodHashResponse{Found: true, TenantId: owner, PlaybackId: "pb"},
			missing: &commodorepb.ResolveVodHashResponse{},
		},
	} {
		viewerCtx := context.WithValue(context.WithValue(context.Background(), ctxkeys.KeyAuthType, "jwt"), ctxkeys.KeyTenantID, viewer)
		for _, call := range []struct {
			name    string
			ctx     context.Context
			expect  func(sqlmock.Sqlmock)
			want    proto.Message // nil: the full answer
			code    codes.Code
			counted float64
		}{
			{"viewer's token", viewerCtx, func(m sqlmock.Sqlmock) {
				m.ExpectQuery(tc.query).WithArgs("h", true, viewer).WillReturnError(sql.ErrNoRows)
				m.ExpectQuery(tc.query).WithArgs("h", false, "").WillReturnRows(tc.row)
			}, tc.reduced, codes.OK, 1},
			{"viewer's token, unknown hash", viewerCtx, func(m sqlmock.Sqlmock) {
				m.ExpectQuery(tc.query).WithArgs("h", true, viewer).WillReturnError(sql.ErrNoRows)
				m.ExpectQuery(tc.query).WithArgs("h", false, "").WillReturnError(sql.ErrNoRows)
			}, tc.missing, codes.OK, 0},
			{"viewer's token, failing database", viewerCtx, func(m sqlmock.Sqlmock) {
				m.ExpectQuery(tc.query).WithArgs("h", true, viewer).WillReturnError(sql.ErrNoRows)
				m.ExpectQuery(tc.query).WithArgs("h", false, "").WillReturnError(errors.New("broken"))
			}, nil, codes.Internal, 0},
			{"service token, unknown hash", serviceCtx(), func(m sqlmock.Sqlmock) {
				m.ExpectQuery(tc.query).WithArgs("h", false, "").WillReturnError(sql.ErrNoRows)
			}, tc.missing, codes.OK, 0},
		} {
			t.Run(name+"/"+call.name, func(t *testing.T) {
				s, mock, done := newMockServer(t)
				defer done()
				compat := prometheus.NewCounterVec(prometheus.CounterOpts{Name: "compat"}, []string{"method"})
				s.metrics = &ServerMetrics{ForeignTenantCompatReads: compat}
				call.expect(mock)
				got, err := tc.lookup(s, call.ctx)
				if status.Code(err) != call.code {
					t.Fatalf("err = %v, want %v", err, call.code)
				}
				if call.want != nil && !proto.Equal(got, call.want) {
					t.Errorf("got %v, want exactly %v", got, call.want)
				}
				if count := testutil.ToFloat64(compat.WithLabelValues(name)); count != call.counted {
					t.Errorf("compatibility answers counted = %v, want %v", count, call.counted)
				}
				if err := mock.ExpectationsWereMet(); err != nil {
					t.Error(err)
				}
			})
		}
	}
}
