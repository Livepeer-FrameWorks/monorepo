-- The platform services the operator's manifest runs on a machine. Empty means
-- the manifest does not say, and any service may register from the machine.
ALTER TABLE quartermaster.infrastructure_nodes
    ADD COLUMN IF NOT EXISTS platform_services TEXT[] NOT NULL DEFAULT ARRAY[]::TEXT[];
