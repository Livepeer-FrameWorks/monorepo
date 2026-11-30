-- Signed tenant grants take their private-source flag from is_platform_official too, so a change to
-- that column alone must refresh media authority.
CREATE OR REPLACE TRIGGER trg_infrastructure_cluster_media_authority
AFTER INSERT OR DELETE OR UPDATE OF deployment_model, owner_tenant_id, cluster_class, is_platform_official,
    cell_id, control_cell_id, eligible_serving_cell_ids, region_id, allow_private_pull_sources, is_active,
    media_consent_revision, media_allow_ingest, media_allow_serve, media_allow_external_source
ON quartermaster.infrastructure_clusters
FOR EACH ROW EXECUTE FUNCTION quartermaster.media_authority_cluster_changed();
