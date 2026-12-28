-- One row per account that is erased, written by the eraser before it changes
-- anything. It is the record of why rows of append-only tables are gone.
CREATE TABLE IF NOT EXISTS purser.tenant_erasures (
    tenant_id UUID PRIMARY KEY,
    request_id UUID NOT NULL,
    started_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- Reports whether this transaction erases the tenant: the eraser names it in a
-- transaction-local setting, and the account is recorded as being erased. The
-- append-only and retention triggers let only such a transaction through, and
-- only for rows of that tenant.
CREATE OR REPLACE FUNCTION purser.erasing_tenant(p_tenant_id UUID)
RETURNS BOOLEAN LANGUAGE plpgsql STABLE AS $$
BEGIN
    IF COALESCE(current_setting('frameworks.erasing_tenant', true), '') <> p_tenant_id::text THEN
        RETURN false;
    END IF;
    RETURN EXISTS (SELECT 1 FROM purser.tenant_erasures WHERE tenant_id = p_tenant_id);
END;
$$;

CREATE OR REPLACE FUNCTION purser.reject_provider_webhook_retry_audit_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND purser.erasing_tenant(OLD.tenant_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'provider webhook retry audit is append-only' USING ERRCODE = '23514';
END;
$$;

CREATE OR REPLACE FUNCTION purser.reject_tenant_verification_event_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND purser.erasing_tenant(OLD.tenant_id) THEN
        RETURN OLD;
    END IF;
    RAISE EXCEPTION 'tenant verification events are append-only' USING ERRCODE = '23514';
END;
$$;

CREATE OR REPLACE FUNCTION purser.reject_automatic_topup_resolution_mutation()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' AND purser.erasing_tenant(OLD.tenant_id) THEN
        RETURN OLD;
    END IF;
    IF TG_OP = 'UPDATE' AND purser.erasing_tenant(OLD.tenant_id)
        AND to_jsonb(NEW) - ARRAY['reason', 'detail'] = to_jsonb(OLD) - ARRAY['reason', 'detail'] THEN
        RETURN NEW;
    END IF;
    RAISE EXCEPTION 'automatic top-up resolutions are append-only' USING ERRCODE = '23514';
END;
$$;

CREATE OR REPLACE FUNCTION purser.retain_operator_invoice_refund_facts()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND purser.erasing_tenant(OLD.tenant_id)
     AND to_jsonb(NEW) - ARRAY['reason', 'source_snapshot', 'last_error'] = to_jsonb(OLD) - ARRAY['reason', 'source_snapshot', 'last_error'] THEN
     RETURN NEW;
 END IF;
 IF ROW(NEW.id,NEW.tenant_id,NEW.invoice_id,NEW.payment_id,NEW.provider,NEW.provider_payment_id,NEW.amount_minor,NEW.currency,NEW.reason,NEW.actor_id,NEW.source_snapshot,NEW.review_fingerprint)
 IS DISTINCT FROM ROW(OLD.id,OLD.tenant_id,OLD.invoice_id,OLD.payment_id,OLD.provider,OLD.provider_payment_id,OLD.amount_minor,OLD.currency,OLD.reason,OLD.actor_id,OLD.source_snapshot,OLD.review_fingerprint)
 THEN RAISE EXCEPTION 'approved refund facts are immutable'; END IF;
 IF OLD.status='succeeded' AND NEW.status<>'succeeded' THEN RAISE EXCEPTION 'settled refund cannot reopen'; END IF;
 RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION purser.retain_automatic_topup_attempt_facts()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP = 'UPDATE' AND purser.erasing_tenant(OLD.tenant_id)
     AND to_jsonb(NEW) - ARRAY['profile_snapshot', 'consent_snapshot'] = to_jsonb(OLD) - ARRAY['profile_snapshot', 'consent_snapshot'] THEN
     RETURN NEW;
 END IF;
 IF ROW(NEW.id,NEW.tenant_id,NEW.settings_revision,NEW.topup_id,NEW.gross_amount_minor,NEW.currency,NEW.budget_month,NEW.customer_id,NEW.payment_method_id,NEW.profile_snapshot,NEW.consent_snapshot)
 IS DISTINCT FROM ROW(OLD.id,OLD.tenant_id,OLD.settings_revision,OLD.topup_id,OLD.gross_amount_minor,OLD.currency,OLD.budget_month,OLD.customer_id,OLD.payment_method_id,OLD.profile_snapshot,OLD.consent_snapshot)
 THEN RAISE EXCEPTION 'automatic payment consent and reserved money are immutable'; END IF;
 IF OLD.provider_payment_id IS NOT NULL AND NEW.provider_payment_id IS DISTINCT FROM OLD.provider_payment_id THEN RAISE EXCEPTION 'automatic payment identity cannot change'; END IF;
 IF OLD.status='settled' AND NEW.status<>'settled' THEN RAISE EXCEPTION 'settled automatic funding cannot reopen'; END IF;
 RETURN NEW;
END;
$$;

CREATE OR REPLACE FUNCTION purser.retain_issued_invoice_line()
RETURNS TRIGGER LANGUAGE plpgsql AS $$
DECLARE issued BOOLEAN;
BEGIN
 IF TG_OP='INSERT' THEN
 SELECT tax_status IN ('ready','no_supply') INTO issued FROM purser.billing_invoices WHERE tenant_id=NEW.tenant_id AND id=NEW.invoice_id;
 ELSE
 SELECT tax_status IN ('ready','no_supply') INTO issued FROM purser.billing_invoices WHERE tenant_id=OLD.tenant_id AND id=OLD.invoice_id;
 END IF;
 IF issued THEN
  -- An erased account's lines go with their invoice, once its retention ended.
  IF TG_OP='DELETE' AND purser.erasing_tenant(OLD.tenant_id) AND EXISTS (
   SELECT 1 FROM purser.billing_invoices WHERE id=OLD.invoice_id AND retention_until<=NOW()
  ) THEN RETURN OLD; END IF;
  IF TG_OP IN ('DELETE','INSERT') THEN RAISE EXCEPTION 'issued invoice lines are immutable'; END IF;
  IF ROW(NEW.tenant_id,NEW.invoice_id,NEW.line_key,NEW.amount,NEW.quantity,NEW.unit_price,NEW.description,NEW.currency,NEW.net_eur_cents,NEW.vat_eur_cents,NEW.gross_eur_cents,NEW.vat_rate_bps,NEW.tax_treatment,NEW.tax_point_at)
  IS DISTINCT FROM ROW(OLD.tenant_id,OLD.invoice_id,OLD.line_key,OLD.amount,OLD.quantity,OLD.unit_price,OLD.description,OLD.currency,OLD.net_eur_cents,OLD.vat_eur_cents,OLD.gross_eur_cents,OLD.vat_rate_bps,OLD.tax_treatment,OLD.tax_point_at)
  THEN RAISE EXCEPTION 'issued invoice lines are immutable'; END IF;
 END IF;
 IF TG_OP='DELETE' THEN RETURN OLD; END IF;
 RETURN NEW;
END;
$$;
