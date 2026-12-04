-- During mixed-version rollout, the previous binary can still write without
-- the current observation hooks. Keep the legacy sweep cadence until the
-- operator has retired those writers and requests a catch-up pass.
ALTER TABLE queue_backlog_bootstrap ADD COLUMN dirty_repair boolean NOT NULL DEFAULT false;
