# Introduction

## What is VaultDB?

VaultDB is an experimental, embeddable single-node SQL database engine written in Go. See [current remediation status](remediation/STATUS.md) for verified behavior and open requirements. It provides a familiar SQL interface with support for transactions, multiple index types, time-travel queries, full-text search, and both embedded Go and network access through PGWire and HTTP.

VaultDB is designed for:

- **Embedded use** — Embed the engine directly in a Go application
- **Standalone server** — Run a single process for local SQL and HTTP evaluation
- **Development and testing** — A local database for development and testing

## Key Features

### SQL Compatibility

VaultDB supports a comprehensive subset of SQL including:

- **DML**: `SELECT`, `INSERT`, `UPDATE`, `DELETE`, `MERGE`, `TRUNCATE`, `COPY FROM/TO`
- **DDL**: `CREATE/DROP/ALTER TABLE`, `CREATE/DROP INDEX`, `CREATE/DROP VIEW`, `CREATE/DROP DATABASE`, `CREATE/DROP FUNCTION`, `PARTITION BY RANGE/HASH`
- **DCL**: `CREATE POLICY`, `ENABLE RLS` (row-level security)
- **TCL**: `BEGIN`, `COMMIT`, `ROLLBACK`, `SAVEPOINT`
- **Set operations**: `UNION`, `UNION ALL`, `INTERSECT`, `EXCEPT`
- **Subqueries**: Correlated and uncorrelated, in SELECT/WHERE/FROM
- **Common Table Expressions**: Including recursive CTEs
- **Window functions**: `ROW_NUMBER`, `RANK`, `DENSE_RANK`, `LAG`, `LEAD`, `FIRST_VALUE`, `LAST_VALUE`, `NTH_VALUE`, aggregate OVER
- **`DISTINCT ON`** for deduplication on specific columns
- **JSONB operators**: Containment (`@>`), reverse containment (`<@`), merge (`||`)
- **130+ built-in functions**: String, math, date/time, JSON, array, aggregate
- **Prepared statements** with parameter binding (`$1`, `$2`, ...)
- **Cost-Based Optimizer (CBO)** utilizing `ANALYZE` statistics stored in `system.pg_statistic` for selectivity estimation and index selection; execution preserves the written JOIN order
- **EXPLAIN** and **EXPLAIN ANALYZE** for query execution plan inspection and runtime profiling
- **Bytecode expression compiler and interpreter** for accelerated expression evaluation and predicate filtering
- **System Views & Management**: `system.pg_stat_activity` for active session tracking, `system.pg_locks` for lock inspection, and `KILL QUERY <id>` for query cancellation
- **COPY FROM/TO** for bulk CSV and JSON import/export
- **Table partitioning** with RANGE and HASH strategies, automatic partition pruning
- **BM25 full-text search** with tokenization, corpus management, and snippet generation

### Single-node Storage Engine

- **Page-based storage** with 8KB pages and PostgreSQL-style slotted layout
- **HOT (Heap-Only Tuples)**: an experimental implementation exists, but HOT updates are disabled during stabilization
- **Write-Ahead Logging (WAL)** with local crash recovery under acceptance
- **MVCC** (Multi-Version Concurrency Control) enabling snapshot isolation and time-travel queries
- **Raft and two-phase commit** are disconnected prototypes. The server WAL is not replicated, so high availability and distributed transactions are not currently supported.
- **Buffer pool** with Clock-Sweep eviction and dirty-page tracking
- **Free Space Map** for O(log n) page allocation
- **AutoVacuum** background worker for automatic dead tuple reclamation and page compaction
- **Checkpointer** process for periodic WAL checkpoints and dirty page flushing
- **Binary tuple encoding** for compact on-disk representation
- **Experimental TDE components** are present; the server rejects explicit requests to enable them from YAML

### Index Types

| Type | Use Case |
|------|----------|
| **B-tree** | Equality and range queries, ordering |
| **Hash** | Fast equality lookups |
| **GIN** | Full-text search, JSONB containment |
| **GiST** | Numeric range/overlap queries |
| **Composite** | Multi-column index |

### Concurrency & Performance

- Three-level locking hierarchy (global → per-table → per-page)
- Optimistic Concurrency Control (OCC) for transaction conflict detection
- Per-page read/write locks exist, but SQL statements are currently serialized by the transaction manager; see [MVCC](mvcc.md).
- Automatic rollback on connection drop
- **Bytecode expression compiler and interpreter** for fast expression execution

### Interfaces & Wire Protocols

- **PGWire** (5432) implements a PostgreSQL wire protocol subset. See [wire protocol and tested paths](tcp-protocol.md).
- **HTTP** (8080) includes JSON queries, batch requests, SSE responses and live subscriptions. **Monitor** (5433) serves health, readiness and metrics.
- **Embedded Go** opens a local data directory. Use `(*VaultDB).Query` for one statement and `(*VaultDB).Begin` for a multi-statement transaction.
- **Client libraries** include an HTTP Go SDK and legacy JSON-over-TCP SDKs. See [client compatibility](client.md).

### Security & Data Protection

Token auth, RBAC, TLS, masking, RLS and audit code are present. Their runtime wiring and limitations differ. See [Security](security.md) for the applicable boundaries.

### User-Defined Functions

- **WASM UDF**: Create custom functions in WebAssembly with `CREATE FUNCTION ... LANGUAGE WASM`
- Configurable memory limits and execution timeouts
- Standard SQL UDFs with `LANGUAGE SQL`

### AI Integration

- HTTP embedding provider with a configurable endpoint
- `SEMANTIC_MATCH` and `AI_EMBED` functions for vector-based search
- Optional experimental embedding cache

## Comparison with Other Databases

| Feature | VaultDB | SQLite | PostgreSQL |
|---------|---------|--------|------------|
| Language | Go | C | C |
| Embedded mode | Yes | Yes | No |
| Wire Protocols | PostgreSQL wire subset | No | PostgreSQL Wire |
| CBO & Statistics | Yes (`ANALYZE` & `system.pg_statistic`) | Query Planner | Yes (`ANALYZE`) |
| Heap-Only Tuples (HOT) | Disabled during stabilization | No | Yes |
| HA Clustering | Not supported (prototype only) | No | Streaming / Patroni |
| HTTP API | Built-in | No | Extension |
| MVCC | Yes | No | Yes |
| Time travel | Yes (`AS OF`) | No | Extension |
| WAL recovery | Local WAL | Rollback | ARIES |
| Dynamic Data Masking | Native | No | Extension |
| System Views & Cancellation | `pg_stat_activity`, `pg_locks`, `KILL QUERY` | No | `pg_stat_activity`, `pg_locks`, `pg_cancel_backend` |
| AutoVacuum & Checkpointer | Automatic background workers | Auto-vacuum | Automatic background workers |
| Index types | 5 | 5 | Many |
| Window functions | Yes | 3.25+ | Yes |
| JSON support | Native (JSONB ops) | Limited | Native |
| Full-text search | BM25 | FTS5 | tsvector |
| Table partitioning | RANGE, HASH | No | Yes |
| Audit log | Hash-chain | No | Extension |
| TDE | Experimental | No | Extension |
| COPY FROM/TO | CSV, JSON | No | Yes |
| mTLS | Library code only | No | Yes |
| Drivers / Clients | pgx integration tests, HTTP, embedded Go | C | Multi-lang |
| Deployment | Single node / embedded Go | Single binary | Multi-process |

## License

VaultDB is released under the MIT License.
