# VaultDB

> Current status: single-node experimental software. Raft and 2PC are disconnected prototypes; HOT updates and SQL result caching are disabled. The bytecode VM does not generate machine code. See [transactions](docs/transactions.md) and [embedded API migration](docs/remediation/embedded.md).

SQL database engine with an embedded Go API, single-node server, PostgreSQL wire protocol subset and HTTP API.

**Version: 2.1.0** | **License: MIT**

---

## Why VaultDB?

The embedded engine and server share the storage and SQL execution code. See the [stabilization checklist](docs/remediation/STATUS.md) before evaluating a workload.

| Advantage | What it means |
|-----------|---------------|
| **PostgreSQL Wire Protocol** | A subset of the PostgreSQL wire protocol. Check each driver and query pattern before adoption. |
| **Cost-Based Optimizer (CBO)** | Statistics and selectivity estimation; JOINs execute in source order |
| **Bytecode VM** | AST-to-bytecode expression compiler and interpreter |
| **Encryption components** | Experimental offline tools. Standalone server refuses explicit requests for unsupported at-rest encryption. |
| **Dynamic Data Masking** | Column masking rules and `UNMASK` checks; cross-interface acceptance is open |
| **AutoVacuum & Checkpointer** | Background page flushing and version cleanup. Full checkpoints pause writers. |
| **Enterprise Observability** | `system.pg_stat_activity` & `system.pg_locks` system views with session `KILL QUERY` control |
| **Time Travel out of the box** | Query retained row versions. VACUUM and schema rewrites can remove history. |
| **Built-in RBAC** | CREATE ROLE / GRANT / REVOKE with dynamic permissions via SQL |
| **Local WAL** | Synchronous commit by default. See [recovery limits](docs/wal.md) |
| **WASM UDFs** | Run trusted WASM modules with configured runtime limits |
| **Audit log with hash-chain** | Hash-chain verification with `VERIFY AUDIT LOG`; see [reopen evidence and limits](docs/security.md#audit-and-security-endpoints) |

---

## Features

### SQL Engine & Optimizer

- **DML**: INSERT, UPDATE, DELETE, UPSERT (ON CONFLICT), MERGE, TRUNCATE, COPY FROM/TO, `KILL QUERY`
- **DQL**: SELECT with JOIN, CTE (recursive), window functions, subqueries, DISTINCT ON
- **Optimizer**: Cost-Based Optimizer (CBO), source-order JOIN execution, `ANALYZE` support, `system.pg_statistic` MCV & Equi-depth Histograms
- **Execution Engine**: AST-to-bytecode compiler and interpreter
- **DDL**: CREATE/DROP/ALTER DATABASE/TABLE/INDEX/VIEW/TRIGGER/FUNCTION/PROCEDURE, UNIQUE constraints, UNIQUE indexes, FULLTEXT indexes
- **Types**: INT, BIGINT, FLOAT, BOOL, TEXT, VARCHAR, NUMERIC, JSONB, VECTOR, TIMESTAMPTZ, BLOB, ARRAY
- **JSONB operators**: `->`, `->>`, `@>`, `<@`, `||`, `?`
- **System Views**: `pg_stat_activity`, `pg_locks` for live query monitoring and lock inspection
- **Session Settings**: `SET synchronous_commit = 'off'|'on'` for tunable WAL write-behind latency
- **Table partitioning**: RANGE and HASH partitioning with predicate-based pruning
- **Full-text search**: BM25 ranking, snippet highlighting, stop words
- **Stored functions**: PL/pgSQL interpreter (DECLARE, BEGIN/END, RETURN, RETURN QUERY)
- **HISTORY**: Query row version history with KEY and WHERE filters
- **RBAC**: CREATE ROLE, DROP ROLE, GRANT, REVOKE with dynamic permissions

### Single-node storage

- **AutoVacuum Worker**: Background dead tuple reclamation based on active transaction IDs
- **Checkpointer Worker**: Asynchronous batch page flusher for smooth I/O throughput
- **Buffer Pool**: Clock-Sweep eviction, configurable size

### Security & Privacy

Token authentication, role checks and the audit log are available for local evaluation. Per-user RLS, encryption at rest, audit persistence and TLS enforcement have open acceptance criteria. See [Security](docs/security.md) for connected settings and known gaps.

### Protocols & Connectivity

- **5432** — PostgreSQL wire protocol subset. The repository exercises simple and extended paths using pgx.
- **8080** — HTTP API, SSE responses and an incomplete monitoring dashboard (see Monitoring).
- **5433** — HTTP health, readiness and metrics.
- **Embedded Go** — `Open`, `Query` and `Begin` are available in the server module. See [Transactions](docs/transactions.md).
- **Remote clients** — Use the [HTTP API](docs/api-reference.md), Go HTTP SDK or a driver tested against the [PGWire subset](docs/tcp-protocol.md). The bundled JSON TCP SDKs use a legacy protocol absent from the current listener. See [Clients](docs/client.md).

## Quick Start

From the checkout root with Go 1.26 or newer:

```bash
make build
VAULTDB_AUTH_ENABLED=false ./build/vaultdb-server -host 127.0.0.1 -data "$(mktemp -d)"
```

In another terminal:

```bash
curl -fsS http://127.0.0.1:5433/ready
curl -fsS -H 'Content-Type: application/json' \
  -d '{"query":"CREATE DATABASE demo;"}' http://127.0.0.1:8080/api/query
```

This example uses disposable loopback-only data. See [Quick Start](docs/quickstart.md) for SQL, JSON and SSE examples and [Deployment](docs/deployment.md) for Docker Compose and authentication setup.

## SQL Examples

### RBAC — create roles and grant permissions

```sql
CREATE ROLE analyst WITH PASSWORD 'secure_password';
GRANT SELECT ON users TO analyst;
GRANT SELECT, INSERT ON logs TO analyst;
REVOKE INSERT ON logs FROM analyst;
DROP ROLE analyst;
```

### Table with partitioning

```sql
CREATE TABLE orders (
    id INT,
    order_date DATE,
    amount FLOAT
) PARTITION BY RANGE (order_date) (
    PARTITION p2023 VALUES LESS THAN ('2024-01-01'),
    PARTITION p2024 VALUES LESS THAN ('2025-01-01')
);

-- Partition-key query; verify physical pruning on your workload
SELECT * FROM orders WHERE order_date >= '2024-06-01';
```

### COPY data

```sql
COPY users FROM 'users.csv' WITH (FORMAT CSV, HEADER true);
COPY users TO 'export.jsonl' WITH (FORMAT JSON);
```

### JSONB queries

Use non-NULL JSON objects in `data`; the current containment/key predicates can error on NULL.

```sql
SELECT data->>'name' FROM users WHERE data @> '{"active": true}';
SELECT * FROM users WHERE data ? 'email';
```

### Audit log

```sql
VERIFY AUDIT LOG;
```

### Token management

```sql
REVOKE TOKEN 'vdb_sk_compromised_token_here';
```

### Full-text search

```sql
SELECT content FROM docs WHERE content FTS_MATCH 'database performance';
```

### UNIQUE constraints

```sql
CREATE TABLE users (
    id INT PRIMARY KEY,
    email VARCHAR(255) UNIQUE
);
CREATE UNIQUE INDEX idx_docs_number ON documents (doc_number);
```

### MERGE with VALUES

```sql
MERGE INTO target
USING (VALUES (1, 'Alice'), (2, 'Bob')) AS src(id, name)
ON target.id = src.id
WHEN MATCHED THEN UPDATE SET name = src.name
WHEN NOT MATCHED THEN INSERT (id, name) VALUES (src.id, src.name);
```

### Stored functions

```sql
CREATE FUNCTION get_stats(min_age INT) RETURNS SETOF TEXT AS $$
BEGIN
  RETURN QUERY SELECT name FROM users WHERE age >= min_age;
END;
$$ LANGUAGE plpgsql;
```

---

## Configuration

[Configuration](docs/configuration.md) documents the active command-line flags, YAML and environment options. [vaultdb.yaml.example](vaultdb.yaml.example) is the sample mounted by the container workflow. The server selects the page engine and reads TLS certificate paths from nested YAML or explicit command-line flags.

## Architecture

```
Client (Go/Python/JS/C++) → TCP → Protocol v2 Handshake (anti-replay nonce)
                                       ↓
                              Lexer → Parser → Optimizer → Executor
                                       ↓                    ↓
                              Transaction Manager    Audit Log (hash-chain)
                                       ↓                    ↓
                              WAL (local sync)      Storage Engine
                                       ↓                    ↓
                              Buffer Pool (Clock-Sweep)   Heap Files
```

---

## Project Structure

```
├── server/                     # Go server
│   ├── cmd/vaultdb-server/     # Entry point
│   ├── cmd/vaultdb-backup/     # Backup utility
│   ├── cmd/vaultdb-encrypt/    # Encryption utility
│   ├── internal/               # Server & core modules (25 packages)
│   │   ├── core/               # Core SQL engine modules (13 packages)
│   │   │   ├── executor/       # Query execution + optimizer pushdown
│   │   │   ├── parser/         # SQL parser
│   │   │   ├── storage/        # Storage engine + buffer pool + partitioning
│   │   │   ├── wal/            # Write-Ahead Log
│   │   │   ├── txmanager/      # MVCC transactions
│   │   │   ├── crypto/         # Encryption (AES-256-GCM) + DPAPI
│   │   │   ├── audit/          # Audit log with hash-chain
│   │   │   ├── wasmudf/        # WASM UDF runtime
│   │   │   ├── fts/            # Full-text search (BM25)
│   │   │   └── ...             # index, metrics, ai, lexer
│   │   ├── auth/               # Authentication + RBAC + revocation
│   │   ├── iputil/             # Shared IP extraction utility
│   │   └── ...                 # config, tls, logging, httpserver, etc.
│   ├── benchmarks/             # Regression benchmarks
│   └── go.mod
├── client/                     # Official clients
│   ├── go/                     # Go HTTP and legacy TCP clients
│   ├── python/                 # Python TCP client
│   ├── js/                     # JavaScript/TypeScript TCP client
│   └── lib/                    # C++ client library
├── tools/                      # Security & dev tools
│   ├── sqlfuzz/                # SQL random query generator
│   ├── security/               # Security scripts (SBOM, TLS scan)
│   └── benchstat-gate.sh       # Benchmark regression gate
├── docs/                       # Documentation (55+ files)
│   ├── security/               # Audit reports, self-audits (8 algorithms)
│   ├── benchmarks/             # Baseline metrics
│   ├── hardening/              # Coverage & crash reports
│   └── protocol/               # Historical Protocol v2 draft
├── .github/workflows/          # CI/CD workflow definitions
├── docker-compose.yml
└── Dockerfile
```

---

## Development

```bash
# Run tests
(cd server && go test ./... -v)

# Race detector
(cd server && go test -race ./...)

# Benchmarks
(cd server && go test -bench=. -benchmem ./benchmarks/)

# Fuzz testing
(cd server && go test -fuzz=FuzzParseSQL -fuzztime=30s ./internal/core/parser/)

# Security audit
semgrep scan --config .semgrep ./server
```

---

## Security Pipeline

The repository defines CI jobs for Go tests, race checks, dependency and source scanning, and fuzzing. Gitleaks, Semgrep, Trivy and testssl have separate workflow files. Workflow definitions and historical scan results do not establish which checks a branch requires or that a build passed them. See [.github/workflows](.github/workflows/) and [remediation status](docs/remediation/STATUS.md).

## Documentation

| Category | Files |
|----------|-------|
| Getting started | introduction, quickstart, installation |
| SQL reference | sql-reference, functions, data-types, indexes |
| Features | encryption, transactions, triggers, views, udf, wal, mvcc, storage |
| Security | security, sql-injection-audit (2 reports), self-audits (8 algorithms) |
| Infrastructure | configuration, deployment, deployment-enterprise, architecture |
| Clients | client (Go/Python/JS/C++), tcp-protocol, api-reference |
| Operations | monitoring, backup, hardening-checklist |

Full documentation: [`docs/`](docs/)

---

## Enterprise Deployment

See [Enterprise Deployment Guide](docs/deployment-enterprise.md) for:
- GOGC/GOMEMLIMIT tuning
- Resource sizing (small/medium/large)
- Single-instance orchestration considerations
- Security checklist
- Current TLS and authentication limitations

---

## License

MIT
