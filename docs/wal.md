# Write-Ahead Log

VaultDB uses a local write-ahead log for recovery. The implementation and its crash guarantees are under active remediation; see the [remediation plan](remediation/README.md). Raft is a disconnected prototype and does not replicate the server WAL.

## Commit and Sync

`SET synchronous_commit = 'on'` is the default: commit waits for WAL Sync before reporting success. With `off`, commit does not wait for Sync. Pending work waits until a subsequent Sync; this path has no timer. A crash can lose acknowledged `off` commits. A Sync error does not by itself establish that a transaction rolled back; treat its outcome as uncertain.

The repository also contains a group-commit implementation. Its timer and batching behavior should not be assumed for the SQL commit path.

The optional write-behind buffer is separate from the SQL commit path. Enqueueing a record only confirms admission to the queue. A single worker drains batches in order. Flush waits for in-flight work, and the first write or Sync error remains observable on subsequent appends, flushes, disabling the buffer and closing the WAL. After an error, reopen and run recovery before resuming writes.

## Recovery and checkpoint

Recovery inspects the log and replays applicable records. Checkpoint coordinates persistence and log cleanup; failures and crash windows are covered by ongoing remediation, so do not infer a complete ARIES implementation or unconditional crash guarantees from the presence of the WAL. See [transactions](transactions.md) for session semantics.

### When opening a database fails

Recovery replays physical records against the current generation of each table. For a legacy physical TRUNCATE, the WAL marker allows recovery to recreate a missing first segment. An unreadable table, a gap in heap segments or an incompatible index definition stops recovery before the WAL is retired. Preserve the entire data directory, including the WAL and any `.heap.previous` directories, and investigate on a copy. Do not delete the journal to force the database to open.

When a heap swap was interrupted, recovery checks the newly published files before discarding the previous generation. If validation fails, keep both directories. The previous generation may lack subsequent writes. If a directory sync fails after publication, reopen the database before issuing more writes and inspect the resulting schema.
