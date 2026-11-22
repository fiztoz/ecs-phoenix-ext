-- The activity diff baseline's own observation time. On quiet polls the
-- poller holds an older baseline so the next real movement is rated over
-- the whole quiet stretch; polled_at alone cannot restore that older
-- instant after a restart. NULL = legacy row with no recorded baseline
-- (the poller falls back to polled_at).
--
-- DATETIME, not TIMESTAMP, on purpose: see 005 — MariaDB's implicit
-- TIMESTAMP defaults can rewrite the value, while DATETIME stores the UTC
-- value the Go layer binds.
ALTER TABLE ext_ecs_usage_state ADD COLUMN baseline_at DATETIME NULL;
