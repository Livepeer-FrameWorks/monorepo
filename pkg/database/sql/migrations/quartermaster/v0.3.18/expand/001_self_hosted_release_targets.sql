CREATE OR REPLACE FUNCTION quartermaster.ensure_self_hosted_edge_release_target()
RETURNS TRIGGER
LANGUAGE plpgsql
AS $$
BEGIN
    IF NEW.cluster_type = 'edge' AND NEW.deployment_model = 'self-hosted' THEN
        INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused)
        VALUES (NEW.cluster_id, 'stable', NULL, '{}'::jsonb, false)
        ON CONFLICT (cluster_id) DO NOTHING;
    END IF;
    RETURN NEW;
END;
$$;
CREATE OR REPLACE TRIGGER trg_self_hosted_edge_release_target
AFTER INSERT OR UPDATE OF cluster_type, deployment_model ON quartermaster.infrastructure_clusters
FOR EACH ROW EXECUTE FUNCTION quartermaster.ensure_self_hosted_edge_release_target();

INSERT INTO quartermaster.cluster_release_targets (cluster_id, channel, target_version, rollout_plan, paused)
SELECT cluster_id, 'stable', NULL, '{}'::jsonb, false
FROM quartermaster.infrastructure_clusters
WHERE cluster_type = 'edge' AND deployment_model = 'self-hosted'
ON CONFLICT (cluster_id) DO NOTHING;
