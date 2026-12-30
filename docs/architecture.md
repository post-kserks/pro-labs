# Architecture Overview

## System Architecture

VaultDB is an experimental single-node SQL database engine with the following major components. See [current remediation status](remediation/STATUS.md) for verified paths and known limitations; the cluster packages are disconnected prototypes.

```mermaid
flowchart TB
    pgwire["PGWire 5432"] --> pgSession["Connection session"]
    http["HTTP API 8080"] --> httpSession["HTTP session pool"]
    monitor["HTTP monitor 5433"] --> metrics["Health and metrics"]
    embedded["Embedded Go"] --> goSession["Query or Tx session"]
    pgSession --> sql["Parser and SQL executor"]
    httpSession --> sql
    goSession --> sql
    sql --> tx["Transaction manager"]
    tx --> storage["Page storage"]
    storage --> wal["Local WAL"]
    storage --> buffers["Buffer pool and heap"]
```

## Component Descriptions

### Client Layer

| Component | Port | Protocol | Purpose |
|-----------|------|----------|---------|
| PGWire Server | 5432 | PostgreSQL Wire Protocol v3 | Standard PostgreSQL client compatibility (`psql`, `pgx`, `libpq`, ORMs) |
| SQL Listener | 5432 | PGWire | PostgreSQL wire subset; pgx integration covers simple and extended queries |
| HTTP Server | 8080 | HTTP | JSON API, SSE and dashboard HTML (JavaScript asset route missing) |
| Monitor | 5433 | HTTP | Health, readiness and metrics |
| Monitor | 5433 | HTTP | Health checks, Prometheus metrics |
| Go API | (in-process) | Go function calls | Embedded database access |

### Session Layer

PGWire owns a session per connection. HTTP query handlers lease sessions from the pool, and explicit HTTP transactions retain a session between requests. A session owns:
- Isolated transaction state
- Prepared statement cache
- Session state, selected database and transaction state
- Result cache is disabled for SQL results during stabilization.

### Execution Engine

The executor (`internal/core/executor/`) uses the **Command Pattern** — each SQL statement type is a `Command` with an `Execute()` method. Commands are registered via a reflect-based factory map.

The executor is organized into specialized subsystems:
- **`internal/core/executor/types/types.go`**: Manages DDL objects (`_objects`), foreign key enforcement, and sequences (`_sequences`), along with uniform command execution results (`Result`).
- **`internal/core/executor/commands/`**: Contains subpackages for domain-specific statement execution (`ddl`, `dml`, `sel`, `tx`, `audit`, `auth`).
- **`internal/core/executor/eval/vm/`**: Bytecode VM & Expression Compiler. Compiles AST filter expressions into compact bytecode instructions (`OpPushInt`, `OpLoadColumn`, `OpEq`, `OpAnd`, etc.) for zero-reflection, high-throughput predicate evaluation.
- **`internal/core/executor/optimizer/`**: Cost-Based Optimizer (CBO) with histogram & MCV selectivity estimation (`statistics.go`) and `GlobalStatsRegistry` backed by `system.pg_statistic`. The join-reordering implementation (`join_reorder.go`) is not enabled for execution during stabilization.

**Query pipeline**:
1. **Parse**: SQL text → AST via Lexer (`internal/core/lexer`) and Parser (`internal/core/parser`)
2. **Optimize**: Cost-based optimization (access method selection, source-order joins, predicate pushdown, bytecode compilation)
3. **Execute**: Command.Execute() with ExecutionContext and Bytecode VM evaluation
4. **Return**: Uniform Result type or PostgreSQL wire message response

### Storage Layer

The storage layer (`internal/core/storage/`) is composed of several decomposed subsystems:

- **Page Storage Engine (`internal/core/storage/page/`)**: Manages 8KB pages with PostgreSQL-style slotted layout; the HOT update optimization is currently disabled.
- **Buffer Pool (`internal/core/storage/`)**: Clock-Sweep page cache (PostgreSQL-style) with dirty-page tracking and LSN-aware flushing.
- **AutoVacuum Worker (`internal/core/storage/autovacuum.go`)**: Periodically checks dead-row fractions and invokes vacuum.
- **Checkpointer (`internal/core/storage/page_engine.go`)**: Server main launches the storage checkpoint loop. See [WAL](wal.md) for the persistence boundary.
- **Heap File Management (`internal/core/storage/heap/`)**: Handles segment-based heap file management across disk pages (subdirectory under `internal/core/storage/`).
- **Free Space Map (`internal/core/storage/fsm/`)**: Tracks available space across heap pages for efficient allocation (subdirectory under `internal/core/storage/`).
- **Partition Manager (`internal/core/storage/partition.go`)**: Implements table partitioning (range and hash) directly under `internal/core/storage/` with transparent query routing.
- **WAL (`internal/core/wal/`)**: Local write-ahead logging and recovery.

### Disk Layer

- **Heap Files**: Segment-based page storage (`internal/core/storage/heap/`, up to 131,072 pages per plain segment)
- **Index Files**: B-tree, Hash, GIN, GiST, Composite (`internal/core/index/`, stored as JSON)
- **Catalog**: JSON file tracking databases, tables, row counts, and transaction timestamps (`internal/core/storage/catalog.go`)

## Data Flow: SELECT Query

```
1. SQL text arrives (PGWire/HTTP or embedded Go)
2. Parser tokenizes and parses → AST
3. Optimizer selects access method (SeqScan/IndexScan)
4. Executor reads rows from storage engine
5. Buffer pool serves pages from cache or disk
6. WHERE clause evaluated (Evaluator)
7. GROUP BY / HAVING applied (Aggregator)
8. Window functions computed (WindowFunc)
9. ORDER BY / LIMIT applied
10. The executor returns string rows; each interface encodes the result for its client.
```

## Data Flow: INSERT

```
1. SQL text parsed → InsertStatement
2. Transaction begins (if not already)
3. Values normalized to column types
4. Binary tuple encoded (16-byte header + column data)
5. Tuple inserted into last page of heap file
6. WAL entry written (OpPageInsert)
7. Buffer pool page marked dirty
8. Secondary indexes updated
9. Commit record written to WAL
10. Catalog row count incremented
```

## Data Flow: Crash Recovery

Startup invokes `RecoverFromWAL`. Recovery inspects transaction decisions, replays applicable records, performs undo, then publishes recovered metadata. See [WAL](wal.md) for the durability boundary, fault cases and required handling of recovery errors.

## Concurrency Model

Three-level locking hierarchy:

```
Level 1: e.mu (global)       — DDL operations, catalog mutations
Level 2: t.mu (per-table)    — DML operations (INSERT/UPDATE/DELETE)
Level 3: pageLock (per-page) — Individual page modifications
```

**Lock ordering**: e.mu → t.mu → pageLock (to prevent deadlocks)

**Commit serialization**: Per-table commit locks (sorted acquisition) prevent concurrent commits from conflicting.

## Package Structure

### Server Binaries (`cmd/`)

| Package | Purpose |
|---------|---------|
| `cmd/vaultdb-server` | Server binary entry point |
| `cmd/vaultdb-backup` | Backup/restore CLI tool |
| `cmd/vaultdb-encrypt` | Database encryption management utility (init, status, key generation, migration, rotation) |
| `cmd/check-index` | Index integrity checker utility |

### Core Database Modules (`internal/core/`)

| Package / Path | Purpose |
|----------------|---------|
| `internal/core/executor` | SQL execution engine |
| `internal/core/executor/eval/vm/` | Bytecode expression compiler and interpreter; no native-code JIT |
| `internal/core/executor/optimizer/` | Cost-Based Optimizer (CBO), Histograms/MCV (`statistics.go`), and `GlobalStatsRegistry`; JOIN reordering is disabled |
| `internal/core/executor/types/types.go` | Manages DDL objects (`_objects`), foreign key enforcement, sequences (`_sequences`), and `Result` types |
| `internal/core/executor/commands/` | Domain-specific statement execution (`ddl`, `dml`, `sel`, `tx`, `audit`, `auth` subpackages) |
| `internal/core/parser` | SQL lexer and parser for AST generation |
| `internal/core/lexer` | SQL lexical analyzer and tokenizer |
| `internal/core/storage` | Page storage engine (HOT updates disabled), buffer pool, background workers (`vacuum.go`, `checkpointer.go`), catalog |
| `internal/core/storage/fsm` | Free Space Map subdirectory tracking available space across heap pages |
| `internal/core/storage/heap` | Heap file management subdirectory (segment-based storage) |
| `internal/core/storage/page` | Page layout subdirectory (headers, tuples, item pointers, `ItemFlagRedirect`) |
| `internal/core/storage/partition.go` | Table partitioning (range, hash, list) directly under `internal/core/storage/` |
| `internal/core/wal` | Local write-ahead logging and recovery |
| `internal/core/txmanager` | Transaction manager with Optimistic Concurrency Control (OCC) |
| `internal/core/index` | B-tree, Hash, GIN, GiST, and Composite indexes |
| `internal/core/ai` | AI embedding providers and vector operations |
| `internal/core/audit` | Audit log with hash-chain integrity verification |
| `internal/core/crypto` | Cryptographic utilities and page-level encryption support |
| `internal/core/fts` | Enterprise full-text search engine |
| `internal/core/metrics` | Prometheus metrics collector |
| `internal/core/wasmudf` | WASM UDF runtime for user-defined functions |

### Cluster prototypes (`internal/cluster/`)

*These packages are not integrated with the server WAL or transaction publication path; they provide no production HA or distributed transaction guarantee.*

| Package / Path | Purpose |
|----------------|---------|
| `internal/cluster/raft/` | Disconnected Raft prototype (`RaftNode`); no integrated durable server log replication |

### Server Infrastructure (`internal/`)

| Package | Purpose |
|---------|---------|
| `internal/auth` | HMAC token authentication |
| `internal/backup` | Backup/restore implementation |
| `internal/config` | YAML configuration loader |
| `internal/httpserver` | HTTP API server |
| `internal/iputil` | IP address utilities, client IP extraction, and trusted proxy handling |
| `internal/logging` | Log rotation and audit logging |
| `internal/osdisk` | OS-level disk encryption detection (LUKS, FileVault, BitLocker) |
| `internal/pool` | HTTP executor session pool |
| `internal/protocol` | Native wire protocol definitions (v1 + v2 with handshake) |
| `internal/protocol/pgwire` | PostgreSQL wire protocol server (`PGWireServer`, extended & simple query handler) |
| `internal/security` | Security hardening tests and verification |
| `internal/tls` | TLS helper library; [server wiring](security.md#tls) uses nested YAML or explicit CLI certificate paths |
| `internal/websocket` | Standalone WebSocket package; the HTTP listener uses SSE |
