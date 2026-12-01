//go:build schema_verify

package grpc

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"frameworks/api_tenants/internal/database/quartermasterdb"
	quartermasterpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/quartermaster"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/testutil/dockerpg"
	"google.golang.org/protobuf/proto"
)

func TestReleaseTargetTimeSurvivesTheMessage_RealPG(t *testing.T) {
	verifyReleaseTargetTimeSurvivesTheMessage(t, openQuartermasterRealPG(t, "fw-release-target-time"))
}

func TestReleaseTargetTimeSurvivesTheMessage_RealYugabyte(t *testing.T) {
	db, ok := dockerpg.OpenSharedYugabyteBaseline(t, "quartermaster_release_target_time", "quartermaster")
	if !ok {
		t.Skip("requires shared Yugabyte contract fixture")
	}
	verifyReleaseTargetTimeSurvivesTheMessage(t, db)
}

// A conditional save compares updated_at exactly. If the message changed the
// stored time at all, every save from that read would be refused.
func verifyReleaseTargetTimeSurvivesTheMessage(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := t.Context()
	queries := quartermasterdb.New(db)
	const cluster = "release-target-time"
	if _, err := db.ExecContext(ctx, `INSERT INTO quartermaster.infrastructure_clusters (cluster_id, cluster_name, cluster_type, base_url)
		VALUES ($1, $1, 'edge', 'release-target.example')`, cluster); err != nil {
		t.Fatal(err)
	}
	params := quartermasterdb.UpsertClusterReleaseTargetParams{ClusterID: cluster, Channel: "stable", TargetVersion: "v1.0.0",
		RolloutPlanJSON: `{"batch_size": 12345678901234567890, "max_failed": 1.10}`}
	saved, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, params, nil)
	if err != nil {
		t.Fatal(err)
	}

	// throughMessage returns row as a client gets it and sends it back.
	throughMessage := func(t *testing.T, row quartermasterdb.ClusterReleaseTargetRow) quartermasterdb.ClusterReleaseTargetRow {
		t.Helper()
		wire, err := proto.Marshal(releaseTargetProto(row))
		if err != nil {
			t.Fatal(err)
		}
		var target quartermasterpb.ClusterReleaseTarget
		if err := proto.Unmarshal(wire, &target); err != nil {
			t.Fatal(err)
		}
		if err := target.GetUpdatedAt().CheckValid(); err != nil {
			t.Fatalf("updated_at %s does not fit in the message: %v", row.UpdatedAt, err)
		}
		return quartermasterdb.ClusterReleaseTargetRow{ClusterID: target.GetClusterId(), Channel: target.GetChannel(),
			TargetVersion: target.GetTargetVersion(), RolloutPlanJSON: target.GetRolloutPlanJson(),
			Paused: target.GetPaused(), UpdatedAt: target.GetUpdatedAt().AsTime()}
	}

	// The time as the server itself wrote it.
	if _, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, params, new(throughMessage(t, saved))); err != nil {
		t.Fatalf("save with the time from NOW(): %v", err)
	}

	for _, stored := range []string{
		"2026-12-01 12:00:00+00",
		"2026-12-01 12:00:00.000001+00",
		"2026-12-01 12:00:00.1+00",
		"2026-12-01 12:00:00.123456+00",
		"2026-12-01 12:00:00.999999+00",
		"2026-12-31 23:59:59.999999+00",
		"2026-12-01 12:00:00.654321+05:30",
		"1969-12-31 23:59:59.999999+00",
		// After the last time that Go can hold as nanoseconds since 1970.
		"2300-01-01 00:00:00.000001+00",
		// The last time that a save can still move forward within the message's limit.
		"9999-12-31 23:59:59.999998+00",
	} {
		t.Run(stored, func(t *testing.T) {
			if _, err := db.ExecContext(ctx, `UPDATE quartermaster.cluster_release_targets SET updated_at = $2::timestamptz WHERE cluster_id = $1`, cluster, stored); err != nil {
				t.Fatal(err)
			}
			read, err := queries.GetClusterReleaseTarget(ctx, cluster)
			if err != nil {
				t.Fatal(err)
			}
			expected := throughMessage(t, read)
			var same bool
			if err := db.QueryRowContext(ctx, `SELECT $1::timestamptz = $2::timestamptz`, expected.UpdatedAt, stored).Scan(&same); err != nil {
				t.Fatal(err)
			}
			if !same {
				t.Errorf("the message returned %s for %s", expected.UpdatedAt.Format(time.RFC3339Nano), stored)
			}
			for _, off := range []time.Duration{-time.Microsecond, time.Microsecond} {
				near := expected
				near.UpdatedAt = near.UpdatedAt.Add(off)
				if _, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, params, &near); !errors.Is(err, sql.ErrNoRows) {
					t.Errorf("save with a time %s off: %v, want sql.ErrNoRows", off, err)
				}
			}
			if _, err := queries.SaveClusterReleaseTargetIfUnchanged(ctx, params, &expected); err != nil {
				t.Errorf("save with the returned time: %v", err)
			}
		})
	}
}
