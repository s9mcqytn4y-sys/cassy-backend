-- 20261128000081_table_ops_and_queue_fixes.down.sql

ALTER TABLE subscription_plans DROP CONSTRAINT IF EXISTS chk_subscription_plans_display_tokens;
ALTER TABLE subscription_plans DROP COLUMN IF EXISTS max_display_tokens;
