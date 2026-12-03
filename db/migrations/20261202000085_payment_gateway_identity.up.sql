ALTER TABLE payments
    ADD COLUMN gateway_credential_kind VARCHAR(16),
    ADD COLUMN gateway_merchant_id VARCHAR(64),
    ADD COLUMN gateway_environment VARCHAR(20),
    ADD CONSTRAINT chk_payments_gateway_identity CHECK (
        (gateway_credential_kind IS NULL AND gateway_merchant_id IS NULL AND gateway_environment IS NULL)
        OR (provider = 'midtrans'
            AND gateway_credential_kind IS NOT NULL AND gateway_credential_kind IN ('default', 'byok')
            AND gateway_merchant_id IS NOT NULL AND gateway_merchant_id <> ''
            AND gateway_environment IS NOT NULL AND gateway_environment IN ('sandbox', 'production'))
    );
