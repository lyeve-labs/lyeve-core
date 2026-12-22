-- MSSQL: 015_sys_users_created_at_index
-- Sys_users ordered by created_at and id. See the psql migration.

IF NOT EXISTS (SELECT 1 FROM sys.indexes WHERE name = 'idx_sys_users_created' AND object_id = OBJECT_ID(N'sys_users'))
    CREATE INDEX [idx_sys_users_created] ON [sys_users] ([created_at], [id]);
