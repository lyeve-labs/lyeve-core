ALTER TABLE `sys_device_logins`
    DROP KEY `idx_sys_device_logins_block`,
    DROP COLUMN `requester_block`;
