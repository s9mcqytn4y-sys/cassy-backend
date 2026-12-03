ALTER TABLE payments
    DROP CONSTRAINT chk_payments_gateway_identity,
    DROP COLUMN gateway_credential_kind,
    DROP COLUMN gateway_merchant_id,
    DROP COLUMN gateway_environment;
