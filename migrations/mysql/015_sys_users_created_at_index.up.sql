-- MySQL: 015_sys_users_created_at_index
-- Sys_users ordered by created_at and id. See the psql migration.

SET @lyeve_015_idx = (SELECT COUNT(*) FROM information_schema.statistics
    WHERE table_schema = DATABASE() AND table_name = 'sys_users' AND index_name = 'idx_sys_users_created');
SET @lyeve_015_sql = IF(@lyeve_015_idx = 0,
    'CREATE INDEX `idx_sys_users_created` ON `sys_users` (`created_at`, `id`)',
    'SELECT 1');
PREPARE lyeve_015_stmt FROM @lyeve_015_sql;
EXECUTE lyeve_015_stmt;
DEALLOCATE PREPARE lyeve_015_stmt;
