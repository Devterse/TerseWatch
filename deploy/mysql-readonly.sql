-- TerseWatch read-only account for MySQL 8.x, MySQL 5.7.8+ and MariaDB 10.x/11.x.
--
-- Supported servers and what each uses (same statement in the README and in
-- internal/collector/mysql/mysql.go):
--   MySQL 8.x       : lock waits from performance_schema.data_lock_waits / data_locks;
--                     with performance_schema=OFF from information_schema.INNODB_TRX
--                     (waiting thread only, blocker unknown)
--   MySQL 5.7.8+    : lock waits from information_schema.INNODB_LOCK_WAITS
--                     (5.7.8 is the first with the MAX_EXECUTION_TIME hint)
--   MariaDB 10.x/11.x: lock waits from information_schema.INNODB_LOCK_WAITS
--
-- The collector only sends SHOW GLOBAL STATUS / SHOW GLOBAL VARIABLES (filtered
-- by name), SELECT @@performance_schema and SELECTs on information_schema.PROCESSLIST,
-- information_schema.INNODB_TRX, information_schema.INNODB_LOCK_WAITS and
-- performance_schema.data_lock_waits / data_locks. It never reads table data,
-- so no grant on application schemas is needed.
--
--   PROCESS                     : all threads in PROCESSLIST, INNODB_TRX, lock waits
--   SELECT ON performance_schema: data_lock_waits / data_locks (MySQL 8; harmless elsewhere)
--
-- REPLICATION CLIENT is not needed (no replica status is collected).
-- MAX_USER_CONNECTIONS 2 backs up the collector's own pool cap (max_conns 1..2).
--
-- Replace CHANGE_ME, then: mysql -u root -p < mysql-readonly.sql
-- The host part must match how TerseWatch connects: DSN tcp(127.0.0.1:3306)
-- authenticates as 'tersewatch'@'127.0.0.1'; a unix socket DSN as 'tersewatch'@'localhost'.

CREATE USER 'tersewatch'@'127.0.0.1'
  IDENTIFIED BY 'CHANGE_ME'
  WITH MAX_USER_CONNECTIONS 2;

GRANT PROCESS ON *.* TO 'tersewatch'@'127.0.0.1';
GRANT SELECT ON performance_schema.* TO 'tersewatch'@'127.0.0.1';

-- Matching DSN for /etc/tersewatch/tersewatch.env:
--   MAIN_DB_DSN=tersewatch:CHANGE_ME@tcp(127.0.0.1:3306)/
