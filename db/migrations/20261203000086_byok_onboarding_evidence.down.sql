ALTER TABLE store_payment_credentials
    DROP COLUMN webhook_verified_at,
    DROP COLUMN connection_verified_at;
