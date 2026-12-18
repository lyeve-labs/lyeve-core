-- Sys_users ordered by created_at and id, the order the install-wide account
-- list pages in. Without it every page sorts the whole table.

BEGIN;

CREATE INDEX IF NOT EXISTS idx_sys_users_created ON sys_users (created_at, id);

COMMIT;
