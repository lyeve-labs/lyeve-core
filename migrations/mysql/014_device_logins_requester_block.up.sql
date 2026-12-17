-- MySQL: 014_device_logins_requester_block
-- sys_device_logins.requester_block, the wider network a second open-request
-- cap counts by. See the psql migration.

ALTER TABLE `sys_device_logins`
    ADD COLUMN `requester_block` VARCHAR(64) NOT NULL DEFAULT '',
    ADD KEY `idx_sys_device_logins_block` (`requester_block`, `status`);
