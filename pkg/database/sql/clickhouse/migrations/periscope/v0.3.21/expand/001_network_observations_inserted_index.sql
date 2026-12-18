-- Rollup passes and network readers select rows newer than a snapshot cutoff;
-- the index lets them skip granules inserted before it.
ALTER TABLE periscope.network_observations
    ADD INDEX IF NOT EXISTS network_observations_inserted_minmax inserted_at TYPE minmax GRANULARITY 1;
