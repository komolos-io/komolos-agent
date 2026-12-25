# Decisions

Choices made where the spec was silent or sources disagreed. Newest first.

## 2026-12-25: MySQL and MariaDB live move

- **All engines, not only PostgreSQL.** The founder widened the scope on Dec 25.
  MySQL and MariaDB come first because their replication is built in and free.
- **Dump plus binary log position, not the clone plugin or XtraBackup, as the
  first method.** One method covers MySQL 5.7 to 8.4 and MariaDB, moves a single
  database, allows a version upgrade and needs nothing installed on the source.
  It is slow for very large databases. A parallel copy is the next step.
- **File and position, not GTID.** It works whether GTIDs are on or off, and the
  same way on both engines. The cost: the stream can't follow if the source
  itself fails over to one of its replicas during the move.
- **Read-only mode pauses writes.** It is the only pause the server enforces
  itself. It covers the whole server, so other databases there block the move
  until the engineer accepts it.
- **The replication user is kept out of the source's binary log.** The source's
  own replicas never see it, and any movement of the log after cutover proves
  that someone else wrote.
- **`--migrate db` is the entry point for every engine.** The PostgreSQL
  server-to-server move on `feat/postgres-servers` should be joined to it when
  that branch reaches GitHub.
