-- 20261128000082_klikit_webhook_inbox.up.sql
-- Omnichannel Dual-Mode Hybrid:
-- 1. Optional external_order_ref on orders (e.g. GF-1842, GrabFood/ShopeeFood/Klikit order ID).
-- 2. Opt-in per-store Klikit webhook secret (AEAD encrypted) and durable idempotent webhook inbox.

ALTER TABLE orders
    ADD COLUMN IF NOT EXISTS external_order_ref VARCHAR(64);

CREATE INDEX IF NOT EXISTS idx_orders_store_external_ref
    ON orders(store_id, external_order_ref)
    WHERE external_order_ref IS NOT NULL;

CREATE TABLE IF NOT EXISTS store_klikit_credentials (
    store_id                  UUID PRIMARY KEY REFERENCES stores(id) ON DELETE RESTRICT,
    is_enabled                BOOLEAN NOT NULL DEFAULT false,
    webhook_secret_ciphertext BYTEA NOT NULL,
    webhook_secret_masked     VARCHAR(64) NOT NULL,
    updated_by_user_id        UUID,
    updated_at                TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT fk_store_klikit_updated_by FOREIGN KEY (store_id, updated_by_user_id) REFERENCES users(store_id, id) ON DELETE RESTRICT
);

CREATE TABLE IF NOT EXISTS klikit_webhook_inbox (
    id                UUID PRIMARY KEY DEFAULT uuid_generate_v4(),
    store_id          UUID NOT NULL REFERENCES stores(id) ON DELETE RESTRICT,
    event_type        VARCHAR(64) NOT NULL,
    external_order_id VARCHAR(100) NOT NULL,
    provider_id       VARCHAR(50) NOT NULL DEFAULT '',
    payload           JSONB NOT NULL DEFAULT '{}'::jsonb,
    received_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT uq_klikit_webhook_inbox_dedup UNIQUE (store_id, external_order_id, event_type)
);

CREATE INDEX IF NOT EXISTS idx_klikit_webhook_inbox_store_received
    ON klikit_webhook_inbox(store_id, received_at DESC);

ALTER TABLE store_klikit_credentials ENABLE ROW LEVEL SECURITY;
ALTER TABLE klikit_webhook_inbox ENABLE ROW LEVEL SECURITY;

DO $$
DECLARE
    roles TEXT;
BEGIN
    SELECT string_agg(quote_ident(rolname), ', ' ORDER BY rolname) INTO roles
    FROM pg_roles WHERE rolname IN ('cassy_app', 'mycaffe_app');
    IF roles IS NULL THEN
        RAISE EXCEPTION 'no runtime role (cassy_app or mycaffe_app) exists';
    END IF;

    EXECUTE 'DROP POLICY IF EXISTS p_store_klikit_credentials_tenant_isolation ON store_klikit_credentials';
    EXECUTE format('CREATE POLICY p_store_klikit_credentials_tenant_isolation ON store_klikit_credentials FOR ALL TO %s
        USING (store_id = (SELECT current_store_id())) WITH CHECK (store_id = (SELECT current_store_id()))', roles);
    EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON store_klikit_credentials TO %s', roles);

    EXECUTE 'DROP POLICY IF EXISTS p_klikit_webhook_inbox_tenant_isolation ON klikit_webhook_inbox';
    EXECUTE format('CREATE POLICY p_klikit_webhook_inbox_tenant_isolation ON klikit_webhook_inbox FOR ALL TO %s
        USING (store_id = (SELECT current_store_id())) WITH CHECK (store_id = (SELECT current_store_id()))', roles);
    EXECUTE format('GRANT SELECT, INSERT, UPDATE ON klikit_webhook_inbox TO %s', roles);
END $$;

ALTER TABLE governance_audit_logs DROP CONSTRAINT IF EXISTS chk_gov_audit_action;
ALTER TABLE governance_audit_logs ADD CONSTRAINT chk_gov_audit_action CHECK (
    action IN (
        'LEGAL_ACCEPTED', 'KYB_UPDATED', 'KYB_REVIEWED',
        'BYOK_MIDTRANS_UPDATED', 'BYOK_MIDTRANS_VERIFIED', 'BYOK_MIDTRANS_DISABLED',
        'STORE_CMS_UPDATED', 'NOTIFICATION_CONFIG_UPDATED',
        'NETWORK_NODE_UPSERTED', 'NETWORK_SIMULATION_RUN',
        'CLEARANCE_REQUESTED', 'CLEARANCE_CANCELLED', 'CLEARANCE_EXECUTED',
        'PLATFORM_INVOICE_CREATED', 'PLATFORM_INVOICE_SETTLED',
        'PLATFORM_INVOICE_WEBHOOK_SETTLED', 'PLATFORM_INVOICE_WEBHOOK_CLOSED',
        'MIKROTIK_PROFILE_UPDATED', 'MIKROTIK_RSC_GENERATED',
        'ONBOARDING_STORE_PROVISIONED', 'MOBILE_PROFILE_UPDATED',
        'CLEARANCE_OTP_ISSUED', 'CLEARANCE_PII_ANONYMIZED',
        'KLIKIT_WEBHOOK_UPDATED'
    )
);
