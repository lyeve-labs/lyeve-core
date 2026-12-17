-- MSSQL: 014_device_logins_requester_block
-- sys_device_logins.requester_block, the wider network a second open-request
-- cap counts by. See the psql migration. NVARCHAR for the same reason as
-- requester_net: the Go string parameter is NVARCHAR.

IF COL_LENGTH('sys_device_logins', 'requester_block') IS NULL
    ALTER TABLE [sys_device_logins] ADD [requester_block] NVARCHAR(64) NOT NULL
        CONSTRAINT df_sys_device_logins_block DEFAULT '';

IF NOT EXISTS (SELECT 1 FROM sys.indexes WHERE name = 'idx_sys_device_logins_block')
    CREATE INDEX idx_sys_device_logins_block ON sys_device_logins (requester_block, status);
