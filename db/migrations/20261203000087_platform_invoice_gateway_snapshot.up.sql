-- Historical invoices keep their original encrypted credentials after platform rotation.
-- Existing invoices remain NULL: assigning today's key would invent their provenance.
ALTER TABLE platform_invoices ADD COLUMN gateway_credentials_ciphertext BYTEA;
