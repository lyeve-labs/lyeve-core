IF EXISTS (SELECT 1 FROM sys.indexes WHERE name = 'idx_sys_device_logins_block')
    DROP INDEX idx_sys_device_logins_block ON sys_device_logins;

IF OBJECT_ID(N'df_sys_device_logins_block', N'D') IS NOT NULL
    ALTER TABLE [sys_device_logins] DROP CONSTRAINT df_sys_device_logins_block;

IF COL_LENGTH('sys_device_logins', 'requester_block') IS NOT NULL
    ALTER TABLE [sys_device_logins] DROP COLUMN [requester_block];
