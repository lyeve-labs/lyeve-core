IF EXISTS (SELECT 1 FROM sys.indexes WHERE name = 'idx_sys_users_created' AND object_id = OBJECT_ID(N'sys_users'))
    DROP INDEX [idx_sys_users_created] ON [sys_users];
