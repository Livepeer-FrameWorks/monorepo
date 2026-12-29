-- The requests to drop replaced versions of media refuse rows of a tenant whose
-- media is erased, as every table with a tenant column does.
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.replaced_copy_drops;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.replaced_copy_drops
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.replaced_version_fanouts;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.replaced_version_fanouts
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
DROP TRIGGER IF EXISTS skip_erased_tenant ON foghorn.replaced_version_peer_notices;
CREATE TRIGGER skip_erased_tenant BEFORE INSERT ON foghorn.replaced_version_peer_notices
    FOR EACH ROW EXECUTE FUNCTION foghorn.skip_erased_tenant_row('closed');
