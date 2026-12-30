# Wire Protocols

VaultDB 2.1 starts a PostgreSQL wire protocol listener on port 5432. The HTTP API is separate on port 8080 and the monitoring listener defaults to port 5433.

## PostgreSQL wire protocol

The listener accepts a PostgreSQL v3 startup message. With authentication enabled, the server sends PostgreSQL's cleartext password challenge and expects the VaultDB API token as the password. Use a disposable loopback process for plaintext tests. See [Security](security.md) for client-side TLS verification and the server-side enforcement settings and remaining mTLS limitation.

To connect to the database created in [Quick Start](quickstart.md):

```bash
psql 'postgres://postgres@127.0.0.1:5432/demo?sslmode=disable'
```

- **Simple Query** executes SQL sent in `Query` messages. The raw protocol path passed, but high-level pgx simple mode rejects this server because the startup response does not advertise `standard_conforming_strings=on`. Use pgx extended mode; do not override the driver safety check. psql has not been run on the current host.
- **Extended Query** has handlers for Parse, Bind, Describe, Execute, Flush and Sync. The pgx integration exercises parameterized DDL and CRUD. Portal limits, error handling and wider driver behavior require separate acceptance.
- **Transactions** run in a connection's session. See [Transactions](transactions.md) for commands, isolation and commit outcomes.

Driver integration tests for simple and extended query paths are in [integration_test.go](../server/internal/protocol/pgwire/integration_test.go). The server accepts a subset of PostgreSQL wire and SQL behavior. Verify your client's exact configuration and query patterns before depending on them.

## Legacy JSON over TCP

The [2025-07-02 Protocol v2 draft](protocol/vaultdb-protocol-v2.md) describes a separate NDJSON transport. The current server process does not start a listener for it. The bundled Python, JS, C++ and Go TCP libraries use that framing and cannot speak PGWire.

`POST /api/v2/handshake` is an HTTP endpoint. It returns HTTP protocol metadata and does not change the transport or enable an NDJSON TCP listener. See [HTTP API](api-reference.md) and [Clients](client.md).
