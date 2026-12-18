-- Sys_device_logins.requester_block, the wider network a second open-request
-- cap counts by: the address itself for IPv4 and its /48 for IPv6, where one
-- holder of a /48 can otherwise spread its requests over 65,536 /64s.
-- Existing rows keep the empty default and expire within ten minutes.

BEGIN;

ALTER TABLE sys_device_logins ADD COLUMN IF NOT EXISTS requester_block TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_sys_device_logins_block ON sys_device_logins (requester_block, status);

COMMIT;
