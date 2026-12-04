package quartermasterdb

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

type EdgeReleaseFilter struct {
	Channel *string
	Version *string
}

type EdgeReleaseRow struct {
	Channel        string
	Version        string
	ComponentsJSON string
	PublishedAt    time.Time
}

func (q *Queries) ListEdgeReleases(ctx context.Context, filter EdgeReleaseFilter) ([]EdgeReleaseRow, error) {
	where := []string{"TRUE"}
	args := []any{}
	if filter.Channel != nil {
		args = append(args, *filter.Channel)
		where = append(where, fmt.Sprintf("channel = $%d", len(args)))
	}
	if filter.Version != nil {
		args = append(args, *filter.Version)
		where = append(where, fmt.Sprintf("version = $%d", len(args)))
	}
	rows, err := q.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT channel, version, components::text, published_at
		FROM quartermaster.edge_releases
		WHERE %s
		ORDER BY channel, published_at DESC, version DESC
	`, strings.Join(where, " AND ")), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []EdgeReleaseRow{}
	for rows.Next() {
		var row EdgeReleaseRow
		if err := rows.Scan(&row.Channel, &row.Version, &row.ComponentsJSON, &row.PublishedAt); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

type UpsertEdgeReleaseParams struct {
	Channel, Version, ComponentsJSON string
	PublishedAt                      time.Time
}

func (q *Queries) UpsertEdgeRelease(ctx context.Context, arg UpsertEdgeReleaseParams) (EdgeReleaseRow, error) {
	row := q.db.QueryRowContext(ctx, `
		INSERT INTO quartermaster.edge_releases (channel, version, components, published_at)
		VALUES ($1, $2, $3::jsonb, $4)
		ON CONFLICT (channel, version) DO UPDATE SET
			components = EXCLUDED.components,
			published_at = EXCLUDED.published_at
		RETURNING channel, version, components::text, published_at
	`, arg.Channel, arg.Version, arg.ComponentsJSON, arg.PublishedAt)
	var out EdgeReleaseRow
	err := row.Scan(&out.Channel, &out.Version, &out.ComponentsJSON, &out.PublishedAt)
	return out, err
}

type ClusterReleaseTargetFilter struct{ ClusterID *string }

type ClusterReleaseTargetRow struct {
	ClusterID, Channel, TargetVersion, RolloutPlanJSON string
	Paused                                             bool
	UpdatedAt                                          time.Time
}

func (q *Queries) ListClusterReleaseTargets(ctx context.Context, filter ClusterReleaseTargetFilter) ([]ClusterReleaseTargetRow, error) {
	if _, err := q.db.ExecContext(ctx, `
		INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused)
		SELECT cluster.cluster_id, 'stable', NULL, '{}'::jsonb, false
		FROM quartermaster.infrastructure_clusters AS cluster
		LEFT JOIN quartermaster.cluster_release_targets AS target ON target.cluster_id = cluster.cluster_id
		WHERE cluster.cluster_type = 'edge' AND cluster.deployment_model = 'self-hosted'
			AND target.cluster_id IS NULL
		ON CONFLICT (cluster_id) DO NOTHING
	`); err != nil {
		return nil, err
	}
	where := "TRUE"
	args := []any{}
	if filter.ClusterID != nil {
		where = "cluster_id = $1"
		args = append(args, *filter.ClusterID)
	}
	rows, err := q.db.QueryContext(ctx, fmt.Sprintf(`
			SELECT cluster_id, channel, COALESCE(target_version, ''), rollout_plan::text, COALESCE(paused, false), updated_at
		FROM quartermaster.cluster_release_targets
		WHERE %s
		ORDER BY updated_at DESC, cluster_id
	`, where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := []ClusterReleaseTargetRow{}
	for rows.Next() {
		var row ClusterReleaseTargetRow
		if err := rows.Scan(&row.ClusterID, &row.Channel, &row.TargetVersion, &row.RolloutPlanJSON, &row.Paused, &row.UpdatedAt); err != nil {
			return nil, err
		}
		result = append(result, row)
	}
	return result, rows.Err()
}

type UpsertClusterReleaseTargetParams struct {
	ClusterID, Channel, TargetVersion, RolloutPlanJSON string
	Paused                                             bool
}

func (q *Queries) UpsertClusterReleaseTarget(ctx context.Context, arg UpsertClusterReleaseTargetParams) (ClusterReleaseTargetRow, error) {
	row := q.db.QueryRowContext(ctx, `
			INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused, updated_at)
			VALUES ($1, $2, NULLIF($3, ''), $4::jsonb, $5, NOW())
		ON CONFLICT (cluster_id) DO UPDATE SET
			channel = EXCLUDED.channel,
			target_version = EXCLUDED.target_version,
			rollout_plan = EXCLUDED.rollout_plan,
			paused = EXCLUDED.paused,
			updated_at = GREATEST(NOW(), cluster_release_targets.updated_at + INTERVAL '1 microsecond')
		RETURNING cluster_id, channel, COALESCE(target_version, ''), rollout_plan::text, COALESCE(paused, false), updated_at
	`, arg.ClusterID, arg.Channel, arg.TargetVersion, arg.RolloutPlanJSON, arg.Paused)
	var out ClusterReleaseTargetRow
	err := row.Scan(&out.ClusterID, &out.Channel, &out.TargetVersion, &out.RolloutPlanJSON, &out.Paused, &out.UpdatedAt)
	return out, err
}

// SaveClusterReleaseTargetIfUnchanged saves the target only while the stored
// row still has every value of expected. A nil expected creates the target
// only when there is none. It returns sql.ErrNoRows when nothing was saved.
//
// updated_at alone cannot show a change. A writer that sets it to NOW() can
// repeat or lower it, so the other values are compared too.
func (q *Queries) SaveClusterReleaseTargetIfUnchanged(ctx context.Context, arg UpsertClusterReleaseTargetParams, expected *ClusterReleaseTargetRow) (ClusterReleaseTargetRow, error) {
	var row *sql.Row
	if expected == nil {
		row = q.db.QueryRowContext(ctx, `
			INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused, updated_at)
			VALUES ($1, $2, NULLIF($3, ''), $4::jsonb, $5, NOW())
			ON CONFLICT (cluster_id) DO NOTHING
			RETURNING cluster_id, channel, COALESCE(target_version, ''), rollout_plan::text, COALESCE(paused, false), updated_at
		`, arg.ClusterID, arg.Channel, arg.TargetVersion, arg.RolloutPlanJSON, arg.Paused)
	} else {
		row = q.db.QueryRowContext(ctx, `
			UPDATE quartermaster.cluster_release_targets SET
				channel = $2,
				target_version = NULLIF($3, ''),
				rollout_plan = $4::jsonb,
				paused = $5,
				updated_at = GREATEST(NOW(), updated_at + INTERVAL '1 microsecond')
			WHERE cluster_id = $1 AND channel = $6 AND COALESCE(target_version, '') = $7
				AND rollout_plan = $8::jsonb AND paused = $9 AND updated_at = $10
			RETURNING cluster_id, channel, COALESCE(target_version, ''), rollout_plan::text, COALESCE(paused, false), updated_at
		`, arg.ClusterID, arg.Channel, arg.TargetVersion, arg.RolloutPlanJSON, arg.Paused,
			expected.Channel, expected.TargetVersion, expected.RolloutPlanJSON, expected.Paused, expected.UpdatedAt)
	}
	var out ClusterReleaseTargetRow
	err := row.Scan(&out.ClusterID, &out.Channel, &out.TargetVersion, &out.RolloutPlanJSON, &out.Paused, &out.UpdatedAt)
	return out, err
}

// LockClusterReleaseTargetIfUnchanged locks the stored target until the
// transaction ends, only while it still has every value of expected. It returns
// sql.ErrNoRows when the target changed or is missing. Lock several targets in
// order of their cluster IDs.
func (q *Queries) LockClusterReleaseTargetIfUnchanged(ctx context.Context, expected ClusterReleaseTargetRow) error {
	var locked bool
	return q.db.QueryRowContext(ctx, `
		SELECT TRUE FROM quartermaster.cluster_release_targets
		WHERE cluster_id = $1 AND channel = $2 AND COALESCE(target_version, '') = $3
			AND rollout_plan = $4::jsonb AND paused = $5 AND updated_at = $6
		FOR UPDATE`, expected.ClusterID, expected.Channel, expected.TargetVersion,
		expected.RolloutPlanJSON, expected.Paused, expected.UpdatedAt).Scan(&locked)
}

// UnpauseLockedClusterReleaseTarget changes only the pause and the update time.
// LockClusterReleaseTargetIfUnchanged must have locked the target.
func (q *Queries) UnpauseLockedClusterReleaseTarget(ctx context.Context, clusterID string) (ClusterReleaseTargetRow, error) {
	row := q.db.QueryRowContext(ctx, `
		UPDATE quartermaster.cluster_release_targets SET
			paused = false,
			updated_at = GREATEST(NOW(), updated_at + INTERVAL '1 microsecond')
		WHERE cluster_id = $1
		RETURNING cluster_id, channel, COALESCE(target_version, ''), rollout_plan::text, COALESCE(paused, false), updated_at
	`, clusterID)
	var out ClusterReleaseTargetRow
	err := row.Scan(&out.ClusterID, &out.Channel, &out.TargetVersion, &out.RolloutPlanJSON, &out.Paused, &out.UpdatedAt)
	return out, err
}

func (q *Queries) EdgeReleaseTargetExists(ctx context.Context, channel, version string) (bool, error) {
	var exists bool
	if strings.TrimSpace(version) == "" {
		err := q.db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM quartermaster.edge_releases
				WHERE channel = $1
			)
		`, channel).Scan(&exists)
		return exists, err
	}
	err := q.db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM quartermaster.edge_releases
			WHERE channel = $1 AND version = $2
		)
	`, channel, version).Scan(&exists)
	return exists, err
}

func (q *Queries) GetClusterReleaseTarget(ctx context.Context, clusterID string) (ClusterReleaseTargetRow, error) {
	row := q.db.QueryRowContext(ctx, `
			SELECT cluster_id, channel, COALESCE(target_version, ''), rollout_plan::text, COALESCE(paused, false), updated_at
		FROM quartermaster.cluster_release_targets
		WHERE cluster_id = $1
	`, clusterID)
	var out ClusterReleaseTargetRow
	err := row.Scan(&out.ClusterID, &out.Channel, &out.TargetVersion, &out.RolloutPlanJSON, &out.Paused, &out.UpdatedAt)
	return out, err
}
