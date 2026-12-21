BEGIN;

DROP INDEX IF EXISTS idx_sys_device_logins_block;
ALTER TABLE sys_device_logins DROP COLUMN IF EXISTS requester_block;

COMMIT;
