-- Bridge's api_request_batch counts its errors by public class, so NotFound
-- and Forbidden runs (ID enumeration) show per tenant.
ALTER TABLE periscope.api_requests
    ADD COLUMN IF NOT EXISTS not_found_count UInt32 DEFAULT 0 AFTER graphql_error_count,
    ADD COLUMN IF NOT EXISTS forbidden_count UInt32 DEFAULT 0 AFTER not_found_count,
    ADD COLUMN IF NOT EXISTS invalid_argument_count UInt32 DEFAULT 0 AFTER forbidden_count,
    ADD COLUMN IF NOT EXISTS unauthenticated_count UInt32 DEFAULT 0 AFTER invalid_argument_count;
