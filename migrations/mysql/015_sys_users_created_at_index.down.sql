SET @lyeve_015_idx = (SELECT COUNT(*) FROM information_schema.statistics
    WHERE table_schema = DATABASE() AND table_name = 'sys_users' AND index_name = 'idx_sys_users_created');
SET @lyeve_015_sql = IF(@lyeve_015_idx > 0,
    'DROP INDEX `idx_sys_users_created` ON `sys_users`',
    'SELECT 1');
PREPARE lyeve_015_stmt FROM @lyeve_015_sql;
EXECUTE lyeve_015_stmt;
DEALLOCATE PREPARE lyeve_015_stmt;
