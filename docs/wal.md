# Write-Ahead Log

VaultDB uses a local write-ahead log for recovery. The implementation and its crash guarantees are under active remediation; see the [remediation plan](remediation/README.md). Raft is a disconnected prototype and does not replicate the server WAL.

## Commit and Sync

With the default `synchronous_commit = 'on'`, commit waits for WAL Sync before reporting success. With `off`, an acknowledgement can precede Sync. A crash can lose changes after the last successful Sync, even if the client received success. An error syncing a written commit leaves its outcome uncertain. Do not retry blindly.

SQL still appends records in order. A write that reaches the batch threshold can wait for Sync even with `off`. The default threshold of 64 counts WAL records. It gives no bound on elapsed time or the number of transactions lost on I/O failure. A later synchronous commit, page eviction, flush, checkpoint or clean close can also synchronize pending records. The server schedules checkpoints every 30 seconds. A delayed or failed checkpoint can extend the window. Embedded Open starts no such loop. Settings belong to a session, so use the same explicit Go transaction for SET and the statements it controls.

The repository also contains a group-commit implementation. Its timer and batching behavior should not be assumed for the SQL commit path.

The optional write-behind buffer is separate from the SQL commit path. Enqueueing a record only confirms admission to the queue. A single worker drains batches in order. Flush waits for in-flight work, and the first write or Sync error remains observable on subsequent appends, flushes, disabling the buffer and closing the WAL. After an error, reopen and run recovery before resuming writes.

## Recovery and checkpoint

Recovery inspects the log and replays applicable records. Checkpoint coordinates persistence and log cleanup; failures and crash windows are covered by ongoing remediation, so do not infer a complete ARIES implementation or unconditional crash guarantees from the presence of the WAL. See [transactions](transactions.md) for session semantics.

### When opening a database fails

Recovery replays physical records against the current generation of each table. For a legacy physical TRUNCATE, the WAL marker allows recovery to recreate a missing first segment. An unreadable table, a gap in heap segments or an incompatible index definition stops recovery before the WAL is retired. Preserve the entire data directory, including the WAL and any `.heap.previous` directories, and investigate on a copy. Do not delete the journal to force the database to open.

When a heap swap was interrupted, recovery checks the newly published files before discarding the previous generation. If validation fails, keep both directories. The previous generation may lack subsequent writes. If a directory sync fails after publication, reopen the database before issuing more writes and inspect the resulting schema.

## Commit timestamps and point-in-time recovery

SQL commit records now include a wall-clock timestamp for both synchronous and asynchronous commit. A targeted WAL test checks that restore-prefix selection includes an earlier commit and excludes one on the cutoff, using the active `vaultdb.wal` file. Recovery of a full physical database at a chosen point, older records without timestamps, archived segment ordering and clock changes remain under acceptance. See the [PITR regression results](remediation/measurements/dot-audit-wal/RESULTS.md).
