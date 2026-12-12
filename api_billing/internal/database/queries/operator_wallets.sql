-- name: GetOperatorLivepeerFunding :one
SELECT COALESCE(SUM(amount_wei) FILTER (WHERE error_message IS NULL
             OR (tx_hash IS NOT NULL AND error_message NOT LIKE sqlc.arg(reverted_pattern)::text)), 0)::text AS committed_wei,
       COALESCE(SUM(amount_wei) FILTER (WHERE tx_hash IS NOT NULL AND error_message IS NULL), 0)::text AS paid_wei
FROM purser.livepeer_funding_attempts
WHERE funding_day = (sqlc.arg(since_at)::timestamptz AT TIME ZONE 'UTC')::date;
