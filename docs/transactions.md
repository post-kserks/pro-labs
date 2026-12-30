# Transactions

VaultDB is experimental single-node software. See the [remediation plan](remediation/README.md) for outstanding recovery and atomicity work, and the [embedded API migration](remediation/embedded.md) for Go applications.

```sql
BEGIN;
INSERT INTO items (id, name) VALUES (1, 'one');
SELECT * FROM items;
COMMIT;
```

`ROLLBACK` discards pending operations. Savepoints permit partial rollback. SQL statement execution is serialized through the transaction manager. Run DDL, MERGE, COPY FROM and UPSERT into partitioned tables outside explicit transactions. TRUNCATE uses versioned deletion.

A transaction sees its own cascading deletes. Rolling back to a savepoint restores all affected levels of the cascade. COMMIT recalculates the affected rows and checks RESTRICT. A successful buffered DELETE can still fail at commit.

## Isolation

`BEGIN` defaults to REPEATABLE READ. READ COMMITTED refreshes the snapshot for each statement, while REPEATABLE READ uses a transaction snapshot. With READ COMMITTED, an intervening write after the first buffered change can cause COMMIT to fail. A read of a table with pending deletes can also fail if row positions have become stale. SERIALIZABLE conservatively conflicts on unrelated changes and does not implement SSI. Applications must handle conflicts and retry where appropriate.

```sql
BEGIN TRANSACTION ISOLATION LEVEL READ COMMITTED;
SELECT * FROM items;
COMMIT;
```

## HTTP sessions

Send `BEGIN` to the query endpoint with the database and retain the returned `session_id`. On the SSE endpoint, read this field from the final `done` event. Include the same database and ID in subsequent requests, including COMMIT or ROLLBACK. For example, the JSON request bodies are:

```json
{"database":"testdb","query":"BEGIN;"}
{"database":"testdb","session_id":"<returned id>","query":"INSERT INTO items (id, name) VALUES (1, 'one');"}
{"database":"testdb","session_id":"<returned id>","query":"COMMIT;"}
```

Sessions expire after five minutes of inactivity; active transactions are rolled back on expiry. Requests without a session ID are stateless except for BEGIN. An unknown ID is rejected.

## PGWire

The simple and extended protocols accept `BEGIN`, `COMMIT` and `ROLLBACK` without parameters. In the extended protocol, Bind prepares the transaction command and Execute runs it. Check the command result for errors before using the transaction status from ReadyForQuery.

## Durability and distribution

`synchronous_commit = 'on'` is the default and waits for WAL Sync. A Sync error after a commit record was written leaves the outcome unknown. Reopen the database and verify the result before retrying. Go clients can use [ErrCommitUnknown](remediation/embedded.md).

With `off`, acknowledged changes can be lost on a crash. Pending work waits for a later Sync and has no timer on this path. See [WAL](wal.md). Raft and two-phase commit are disconnected prototypes and do not provide replication or distributed transactions.
