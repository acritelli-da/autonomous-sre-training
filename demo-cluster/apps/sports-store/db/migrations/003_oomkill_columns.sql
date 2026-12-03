-- The OOMKill scenario used to turn on for every app pod at once
-- (memory_leak_enabled / memory_leak_oom_seconds). It now targets one pod by
-- name (oomkill_pod / oomkill_seconds, added in schema.sql); drop the old
-- columns from databases that have them.
ALTER TABLE demo_settings
    DROP COLUMN IF EXISTS memory_leak_enabled,
    DROP COLUMN IF EXISTS memory_leak_oom_seconds;
