ALTER TABLE store_payment_credentials
    ADD COLUMN connection_verified_at TIMESTAMPTZ,
    ADD COLUMN webhook_verified_at TIMESTAMPTZ;
