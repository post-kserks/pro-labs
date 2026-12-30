# HTTP API Reference

VaultDB exposes its HTTP API on port 8080 by default. Use `Content-Type: application/json` for JSON POST requests. Routes may reply with JSON, SSE, HTML, text or Prometheus metrics.

## Base URL

```
http://localhost:8080
```

## Authentication

Authenticated API routes accept either of these headers:

```
Authorization: Bearer vdb_sk_your_token_here
```

or

```
X-VaultDB-Token: vdb_sk_your_token_here
```

Authentication can be disabled. With auth enabled, `auth.localhost_bypass` defaults to true. Health and readiness are public on both listeners, including when authorization is required for queries.

---

## POST /api/query

Execute a single SQL statement.

### Request

```json
{
  "database": "mydb",
  "query": "SELECT * FROM users WHERE age > $1;",
  "params": ["20"]
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `database` | string | No | Database name (use `""` for DDL like CREATE DATABASE) |
| `query` | string | Yes | SQL statement |
| `params` | array of strings | No | Positional parameters for `$1`, `$2`, ... |
| `session_id` | string | No | Session ID for transaction support. Omit for stateless requests. |

### Response (SELECT)

```json
{
  "status": "ok",
  "type": "rows",
  "columns": ["id", "name", "age"],
  "rows": [
    [1, "Alice", 30],
    [2, "Bob", 25]
  ],
  "affected": 0,
  "duration_ms": 1,
  "session_id": "session-id-if-used"
}
```

### Response (INSERT/UPDATE/DELETE)

```json
{
  "status": "ok",
  "type": "affected",
  "columns": [],
  "rows": [],
  "affected": 3,
  "duration_ms": 0
}
```

### Error Response

```json
{
  "status": "error",
  "error_code": 3002,
  "message": "parse error: syntax error near 'FROM'"
}
```

### Error Codes

| Code | Description |
|------|-------------|
| 3001 | Bad request |
| 3002 | Parse error |
| 3003 | Unknown column |
| 3004 | Storage error |
| 3005 | Transaction session ID missing or unknown |
| 3006 | Rate limited |
| 3007 | NOT NULL constraint violation |
| 3008 | Type mismatch |
| 3009 | Table not found |
| 3010 | Database not found |
| 3011 | Duplicate value (PK/UNIQUE) |
| 3012 | CHECK constraint violation |
| 3013 | Foreign key violation |
| 3014 | Query timeout |
| 5000 | Internal error |

---

## POST /api/query/stream

Execute a query and stream results via Server-Sent Events (SSE).

### Request

Send `query`, optional `database` and optional `session_id`. The stream request does not bind `params`. It executes the SQL statement before emitting events for the materialized result.

### Response

```
Content-Type: text/event-stream

event: columns
data: ["id","name","age"]

event: row
data: ["1","Alice","30"]

event: row
data: ["2","Bob","25"]

event: done
data: {}
```

Rows are sent as string arrays. A SQL failure before the SSE response can produce an HTTP error. With an existing session ID the stream endpoint can execute statements within the transaction. For a successful `BEGIN`, the terminal event contains `data: {"session_id":"RETURNED_ID"}`. Keep that ID and the same bearer token for subsequent statements and the final COMMIT or ROLLBACK. Other successful statements still send `data: {}` in the terminal event. A detected write or flush failure delivering a new lease releases it. A response lost after successful delivery to the transport can leave the lease idle until expiry.

---

## Transactions over HTTP

Use `POST /api/query` to create a transaction session. Send the first body without a session ID and read the generated `session_id` from the response. Submit later statements and the final control command with that ID. A rejected SQL statement, including a parse error or missing required parameter on the JSON endpoint, ends the idle transaction owned by that caller. Malformed JSON cannot establish ownership. Extra JSON parameters are tolerated for compatibility.

```json
{"database":"mydb","query":"BEGIN;"}
```

```json
{"database":"mydb","query":"INSERT INTO users VALUES (1, 'Alice', 30);","session_id":"RETURNED_ID"}
```

```json
{"database":"mydb","query":"COMMIT;","session_id":"RETURNED_ID"}
```

Sessions expire after five minutes of inactivity. Errors can end a session. Treat session IDs as sensitive because the current ownership check has open acceptance criteria. A dropped connection during COMMIT can leave the outcome unknown. See [Transactions](transactions.md).

`POST /api/transaction` accepts `database` and `action` (`begin`, `commit` or `rollback`) and uses a fresh session per request. It cannot continue a prior command's transaction.

## POST /api/batch

Execute multiple queries sequentially in independent sessions. Per-item failures are returned in `results`; the batch can succeed partially. Transaction control is rejected in this endpoint.

### Request

```json
{
  "database": "mydb",
  "queries": [
    {"query": "INSERT INTO users VALUES (1, 'Alice');"},
    {"query": "INSERT INTO users VALUES (2, 'Bob');"},
    {"query": "SELECT * FROM users;"}
  ]
}
```

### Response

```json
{
  "results": [
    {"status": "ok", "type": "insert", "affected": 1},
    {"status": "ok", "type": "insert", "affected": 1},
    {"status": "ok", "type": "rows", "columns": ["id","name"], "rows": [[1,"Alice"],[2,"Bob"]]}
  ]
}
```

---

## GET /api/databases

List all databases.

### Response

```json
{
  "databases": [
    {"name": "mydb"},
    {"name": "analytics"},
    {"name": "logs"}
  ]
}
```

---

## GET /api/databases/{db}/tables

List tables in a database.

### Response

```json
{
  "tables": [
    {"name": "users", "row_count": 1000, "created_at": "2026-07-01T10:00:00Z"},
    {"name": "orders", "row_count": 5000, "created_at": "2026-07-01T10:05:00Z"}
  ]
}
```

---

## GET /api/databases/{db}/tables/{table}/schema

Get table schema.

### Response

```json
{
  "name": "users",
  "database": "mydb",
  "columns": [
    {"name": "id", "type": "INT", "primary_key": true},
    {"name": "name", "type": "TEXT", "not_null": true},
    {"name": "email", "type": "VARCHAR", "varchar_len": 255}
  ],
  "row_count": 1000
}
```

---

## GET /api/databases/{db}/tables/{table}/data

Fetch rows with optional filtering.

### Query Parameters

Filter by column values using operators:

| Parameter | Operator | Example |
|-----------|----------|---------|
| `col=value` | Equality | `?name=Alice` |
| `col=gt.value` | Greater than | `?age=gt.25` |
| `col=lt.value` | Less than | `?age=lt.50` |
| `col=like.pattern` | LIKE match | `?name=like.Ali%` |

### Response

This route serializes the executor result directly. Its field names include `Type`, `Columns` and `Rows`, with string-valued row cells.

## POST /api/databases/{db}/tables/{table}/data

Insert a JSON array using a typed SQL INSERT through the executor. The regression test [TestRESTTableInsertUsesSQLConstraints](../server/internal/httpserver/transaction_owner_test.go) checks the corrected CHECK constraint path. Objects must match the target schema; missing keys are supplied as NULL and unknown columns are rejected. Wider equivalence of every constraint, RLS policy, and client encoding remains under acceptance.

### Request

```json
[
  {"name": "Alice", "email": "alice@example.com", "age": 30},
  {"name": "Bob", "email": "bob@example.com", "age": 25}
]
```

### Response

```json
{
  "message": "inserted 2 rows"
}
```

---

## GET /api/docs/openapi.json

Auto-generated OpenAPI 3.0 specification covering all discovered database+table pairs.

---

## GET /api/live

Subscribe to live query updates via SSE.

### Query Parameters

| Parameter | Description |
|-----------|-------------|
| `database` | Database name |
| `query` | SELECT query to subscribe to |

### Response

The response uses unnamed SSE messages (`data: <JSON>`) for the initial query result and subsequent broadcasts. The initial result serializes the executor result, with fields such as `Type`, `Columns` and `Rows`. Delivery depends on the configured buffer and drop policy. Authorization and event filtering across pushed updates remain under acceptance.

## GET /health

Liveness reports HTTP 200 with a JSON status of `ok` or `degraded`. On port 8080 the unauthenticated response contains only `status` when auth is enabled. The monitor on port 5433 returns details without a token.

### Response

```json
{
  "status": "ok",
  "version": "2.1.0",
  "uptime_s": 3600,
  "connections": 5,
  "wal_enabled": true,
  "time_travel": true,
  "checks": {
    "storage": {"status": "pass"},
    "wal": {"status": "pass"},
    "session_pool": {"status": "pass", "active": 1, "idle": 9, "max": 100}
  }
}
```

---

## GET /ready

Readiness probe. Returns 200 if storage is reachable, 503 otherwise.

---

## GET /metrics

Prometheus metrics endpoint. See [Monitoring](monitoring.md) for details.

---

## GET /dashboard

Inline HTML scaffold on the API listener. The auth middleware applies when enabled. The referenced JavaScript route `/dashboard.js` is missing (HTTP 404), so the Refresh button and displayed metrics are not a working interactive UI. The separate Vite bundle builds but is not mounted by this server.

---

## Admin routes

Both routes use authentication middleware. Their URL prefix is separate from application routes. The current handlers do not independently enforce an admin role.

- `POST /admin/revoke-token` requires enabled authentication and a valid admin token, including on loopback. It accepts `{"token":"TOKEN"}` and returns `{"status":"ok","message":"token revoked"}`. Disabled authentication or non-admin role returns 403; missing/invalid token returns 401 when authentication is enabled. Revocation across restart remains under acceptance.
- `GET /admin/security-status` requires an admin token when authentication is enabled, including on loopback. It returns uptime, Go version and static security status fields. The route does not query CI, verify the audit chain or report working TDE.

## POST /api/v2/handshake

This optional HTTP route accepts a JSON handshake request with `type`, `client_version` and `client_name`. It replies with metadata including `protocol_version`, `server_version` and `supported_features`. These fields describe the protocol schema. They do not activate a transport or settings. See [Wire Protocol](tcp-protocol.md) for the actual TCP listener.
