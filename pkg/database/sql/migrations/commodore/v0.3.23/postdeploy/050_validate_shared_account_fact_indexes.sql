DO $$
DECLARE
    invalid_indexes NAME[];
BEGIN
    SELECT array_agg(expected.index_name ORDER BY expected.index_name)
      INTO invalid_indexes
      FROM (VALUES
          ('idx_auth_sessions_created_ip'::NAME, 'commodore.auth_sessions'::regclass),
          ('idx_commodore_users_email_domain'::NAME, 'commodore.users'::regclass)
      ) AS expected(index_name, table_oid)
      LEFT JOIN pg_namespace index_namespace
        ON index_namespace.nspname = 'commodore'
      LEFT JOIN pg_class index_relation
        ON index_relation.relnamespace = index_namespace.oid
       AND index_relation.relname = expected.index_name
      LEFT JOIN pg_index index_state
        ON index_state.indexrelid = index_relation.oid
     WHERE index_relation.oid IS NULL
        OR index_relation.relkind NOT IN ('i', 'I')
        OR NOT COALESCE(index_state.indisvalid, FALSE)
        OR NOT COALESCE(index_state.indisready, FALSE)
        OR index_state.indrelid IS DISTINCT FROM expected.table_oid
        OR index_state.indnkeyatts IS DISTINCT FROM 2
        OR index_state.indpred IS NULL
        OR COALESCE(pg_get_indexdef(index_relation.oid), '') ~ ' HASH([, )])';

    IF invalid_indexes IS NOT NULL THEN
        RAISE EXCEPTION 'shared account fact indexes are absent, invalid, or hash-sharded: %',
            array_to_string(invalid_indexes, ', ');
    END IF;
END;
$$;
