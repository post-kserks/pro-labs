# MVCC and Concurrency Control

Transactions use snapshots and pending operations to provide visibility of their own changes. SQL statements are serialized by the transaction manager. `BEGIN` defaults to REPEATABLE READ; READ COMMITTED refreshes its snapshot per statement. SERIALIZABLE conservatively conflicts on intervening unrelated changes and is not SSI. See [transactions](transactions.md) for syntax and limitations.

The manager tracks transaction and publication versions and checks conflicts at commit. A conflict requires the application to retry as appropriate. TRUNCATE uses versioned deletion so older snapshots can retain their view. HOT updates are disabled.

VACUUM reclaims obsolete versions subject to the active snapshot horizon. The transaction manager can spill pending operations to a temporary file when its configured spill directory is set and the threshold is reached; the default threshold is 10,000 operations.

Crash recovery and atomicity remain under active work; see the [remediation plan](remediation/README.md) and [WAL](wal.md).
