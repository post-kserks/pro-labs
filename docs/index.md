# VaultDB Documentation

**Version 2.1.0 (experimental single-node engine)**

VaultDB is an experimental, embeddable SQL database engine with a subset of PostgreSQL Wire Protocol (`pgwire`), statistics (`ANALYZE` & `system.pg_statistic`), a bytecode expression interpreter, and local WAL recovery. Raft and two-phase commit are disconnected prototypes; HOT updates, result caching, and join reordering are disabled in the stabilization build. See the [current remediation status](remediation/STATUS.md) for verified scenarios and outstanding limitations. See the [documentation audit](remediation/DOCUMENTATION.md) for checked examples and open deployment and security requirements.

---

## Table of Contents

### Getting Started

- [Introduction](introduction.md) — What VaultDB is and what it does
- [Installation](installation.md) — Building from source, Docker, Docker Compose
- [Quick Start](quickstart.md) — Local SQL, JSON and SSE examples
- [Deployment](deployment.md) — Deployment and evaluation guide
- [Deployment (Enterprise)](deployment-enterprise.md) — Single-instance evaluation and sizing considerations

### User Guide

- [Configuration](configuration.md) — Runtime settings and parsed options
- [SQL Reference](sql-reference.md) — Complete SQL syntax reference
- [Data Types](data-types.md) — Supported column types and their properties
- [Functions and Operators](functions.md) — All built-in functions, operators, and expressions
- [Indexes](indexes.md) — B-tree, Hash, GIN, GiST, Composite indexes
- [Transactions](transactions.md) — BEGIN/COMMIT/ROLLBACK, SAVEPOINT, isolation
- [Views](views.md) — Creating and using views
- [Triggers](triggers.md) — AFTER triggers for INSERT, UPDATE, DELETE
- [Sequences](sequences.md) — AUTO_INCREMENT and sequence management
- [User-Defined Functions](udf.md) — Creating custom functions and WASM UDFs
- [Security](security.md) — Authentication, TLS, RLS and audit limitations

### Architecture

- [Architecture Overview](architecture.md) — System design, component interaction
- [Storage Engine](storage.md) — Page-based storage, heap files, tuple format
- [WAL and Recovery](wal.md) — Write-ahead logging, ARIES-style crash recovery
- [MVCC and Concurrency](mvcc.md) — Multi-version concurrency control, locking hierarchy
- [Query Optimizer](optimizer.md) — Cost-based optimization, index selection, join strategies

### Administration

- [Backup and Restore](backup.md) — Backup format, procedures, CLI tool
- [Monitoring and Metrics](monitoring.md) — Prometheus metrics, health checks, dashboards
- [Encryption](encryption.md) — Experimental TDE components and CLI status
- [Hardening Checklist](hardening-checklist.md) — Historical Phase 7 checks
- [Security Instructions](security/security-instruction.md) — Historical security plan (2026-07-14)
- [Benchmarks Summary](benchmarks/baseline-summary.md) — Performance baselines and stress testing

### Reference

- [HTTP API Reference](api-reference.md) — REST endpoints, request/response formats
- [TCP Protocol](tcp-protocol.md) — Current PGWire listener
- [Protocol v2 Specification](protocol/vaultdb-protocol-v2.md) — Historical JSON-over-TCP draft (2025-07-02)
- [Clients](client.md) — Go HTTP, embedded Go, PGWire and legacy SDK status
- [AI and Semantic Search](ai.md) — Embedding providers, vector operations
- [Glossary](glossary.md) — Terminology reference
