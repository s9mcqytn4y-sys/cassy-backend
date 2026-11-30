-- 20261128000081_table_ops_and_queue_fixes.up.sql
-- 1. Add max_display_tokens quota column to subscription_plans (Starter/Trial = 1 Queue TV, Pro/Enterprise = 0 unlimited).
-- 2. Fix track_order_by_token(BYTEA) active queue count to check 'queued' instead of non-existent 'confirmed'.

ALTER TABLE subscription_plans
    ADD COLUMN IF NOT EXISTS max_display_tokens INT NOT NULL DEFAULT 0;

ALTER TABLE subscription_plans DROP CONSTRAINT IF EXISTS chk_subscription_plans_display_tokens;
ALTER TABLE subscription_plans ADD CONSTRAINT chk_subscription_plans_display_tokens
    CHECK (max_display_tokens >= 0);

COMMENT ON COLUMN subscription_plans.max_display_tokens IS 'Active TV queue display tokens allowed; 0 = unlimited';

UPDATE subscription_plans
SET max_display_tokens = 1, updated_at = NOW()
WHERE code IN ('trial_14d', 'starter_umkm');

DROP FUNCTION IF EXISTS track_order_by_token(BYTEA);
CREATE OR REPLACE FUNCTION track_order_by_token(p_token_hash BYTEA)
RETURNS TABLE (
    store_name             VARCHAR,
    order_number           VARCHAR,
    queue_number           VARCHAR,
    status                 VARCHAR,
    payment_status         VARCHAR,
    updated_at             TIMESTAMPTZ,
    expires_at             TIMESTAMPTZ,
    estimated_prep_minutes INT
)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = public, pg_temp
AS $$
    SELECT
        s.name,
        o.order_number,
        o.queue_number,
        o.status,
        o.payment_status,
        o.updated_at,
        o.expires_at,
        CASE
            WHEN o.status IN ('ready', 'served', 'completed', 'cancelled') THEN 0
            ELSE (
                COALESCE((
                    SELECT MAX(COALESCE(p.prep_minutes, ksc.default_prep_minutes, 5))
                    FROM order_items oi
                    LEFT JOIN products p ON p.store_id = oi.store_id AND p.id = oi.product_id
                    LEFT JOIN kitchen_station_configs ksc ON ksc.store_id = oi.store_id AND ksc.prep_station = p.prep_station
                    WHERE oi.store_id = o.store_id AND oi.order_id = o.id
                ), 5)
                + LEAST(30, COALESCE((
                    SELECT COUNT(*)::int * COALESCE((
                        SELECT MAX(k.per_active_order_minutes)
                        FROM kitchen_station_configs k
                        WHERE k.store_id = o.store_id
                    ), 2)
                    FROM orders q
                    WHERE q.store_id = o.store_id
                      AND q.id <> o.id
                      AND q.status IN ('queued', 'preparing')
                      AND q.created_at < o.created_at
                ), 0))
            )
        END AS estimated_prep_minutes
    FROM orders o
    JOIN stores s ON s.id = o.store_id AND s.deleted_at IS NULL
    WHERE o.tracking_token_hash = p_token_hash
      AND NOT (o.status IN ('served', 'completed', 'cancelled') AND o.updated_at < NOW() - INTERVAL '24 hours')
    LIMIT 1;
$$;

REVOKE ALL ON FUNCTION track_order_by_token(BYTEA) FROM PUBLIC;
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'cassy_app') THEN
        EXECUTE 'GRANT EXECUTE ON FUNCTION track_order_by_token(BYTEA) TO cassy_app';
    END IF;
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'mycaffe_app') THEN
        EXECUTE 'GRANT EXECUTE ON FUNCTION track_order_by_token(BYTEA) TO mycaffe_app';
    END IF;
END $$;
