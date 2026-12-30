# Quick Start

## Start a local server

Use the [native build instructions](installation.md), then start it from the checkout root:

```bash
VAULTDB_AUTH_ENABLED=false ./build/vaultdb-server -host 127.0.0.1 -data "$(mktemp -d)"
```

The example binds to loopback, uses a disposable data directory and disables authentication. For Docker Compose or a token-authenticated local process, see [Deployment](deployment.md).

## Create a database and run SQL

In a second terminal:

```bash
api=http://127.0.0.1:8080
curl -fsS http://127.0.0.1:5433/ready
curl -fsS -H 'Content-Type: application/json' --data-binary @- "$api/api/query" <<'JSON'
{"query":"CREATE DATABASE demo;"}
JSON
curl -fsS -H 'Content-Type: application/json' --data-binary @- "$api/api/query" <<'JSON'
{"database":"demo","query":"CREATE TABLE users (id INT PRIMARY KEY, name TEXT NOT NULL, age INT);"}
JSON
curl -fsS -H 'Content-Type: application/json' --data-binary @- "$api/api/query" <<'JSON'
{"database":"demo","query":"INSERT INTO users VALUES (1, 'Alice', 30), (2, 'Bob', 25);"}
JSON
curl -fsS -H 'Content-Type: application/json' --data-binary @- "$api/api/query" <<'JSON'
{"database":"demo","query":"SELECT id, name, age FROM users WHERE age > $1 ORDER BY id;","params":["20"]}
JSON
```

The final JSON response includes `"columns":["id","name","age"]` and `"rows":[[1,"Alice",30],[2,"Bob",25]]`.

## Read a result as SSE

```bash
curl -fsS -N -H 'Content-Type: application/json' --data-binary @- "$api/api/query/stream" <<'JSON'
{"database":"demo","query":"SELECT name FROM users ORDER BY id;"}
JSON
```

The response has one `columns` event, two `row` events and a closing `done` event. See the [HTTP API reference](api-reference.md) for framing and error behavior.

## Try PGWire

With the `psql` executable installed, connect to the database created above:

```bash
psql 'postgres://postgres@127.0.0.1:5432/demo?sslmode=disable' -c 'SELECT id, name FROM users ORDER BY id;'
```

This connection string is for the disposable loopback-only process. Raw Simple Query and pgx extended mode have been tested. The pgx high-level simple mode refuses the missing standard_conforming_strings setting. The psql command is an evaluation example, not a confirmed compatibility guarantee. See [Wire Protocol](tcp-protocol.md) for the protocol and authentication limits, [Transactions](transactions.md) for session usage and [SQL Reference](sql-reference.md) for other SQL examples.
