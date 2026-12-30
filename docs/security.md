# Security

VaultDB 2.1 is experimental. The current security acceptance and recovery gates remain open. See [remediation status](remediation/STATUS.md) and the [documentation audit](remediation/DOCUMENTATION.md) for verified scope and open items.

## Authentication and authorization

The server takes comma-separated raw API tokens from `VAULTDB_API_TOKENS` and uses `VAULTDB_AUTH_SECRET` to hash registered tokens. Each configured startup token has the admin role. A colon-delimited token label or role is not parsed from that variable. When authentication is enabled, startup requires the secret and generates a temporary token if no tokens were configured.

HTTP clients pass `Authorization: Bearer TOKEN` or `X-VaultDB-Token: TOKEN`. The PGWire listener authenticates with the API token as the client's PostgreSQL password. Keep evaluation traffic on loopback or use a client that verifies TLS.

`auth.localhost_bypass` defaults to true. Use explicit `localhost_bypass: false` to test authorization, including if a local proxy serves the application. Role and masking functions are available in SQL; acceptance of their behavior across API paths remains open.

For authenticated tokens with built-in roles, the SQL executor recognizes the writer role’s table and index DDL permissions (CREATE/DROP/ALTER TABLE and CREATE/DROP INDEX) consistently with parser statement types. Writer and reader roles may use BEGIN, COMMIT, ROLLBACK and savepoint control; that does not grant reader write access. Revoked or unknown tokens cannot obtain SQL permissions even if a revoked token is registered again. This is a statement-boundary check, not cancellation of a statement already in progress. COPY, view/trigger body authorization, object-specific grants and broader RBAC are not accepted. [Targeted HTTP, PGWire and manager tests](remediation/measurements/dot-sql-rbac/RESULTS.md).

The HTTP session ID selects an existing transaction. Treat it as sensitive. The current token-authenticated lease is bound to the bearer token; the [ownership regression](../server/internal/httpserver/transaction_owner_test.go) verifies another token cannot take over that session. Auth-disabled routes and configured localhost bypass are not a principal boundary. [HTTP API](api-reference.md) describes the session lifecycle.

## TLS

Set `server.tls.enabled: true` with certificate and key paths in YAML, or supply both `-tls-cert` and `-tls-key`. HTTP API and monitor listen on HTTPS and PGWire negotiates TLS. Explicit flags override certificate paths. Use certificate and hostname verification at the client. Set `server.tls.enforce: true` to reject plaintext PGWire startup; when authentication is enabled, `auth.require_tls_for_token: true` also requires TLS before the password exchange. Loading a certificate alone permits optional plaintext PGWire unless either enforcement setting applies.

The executable enforces the configured minimum TLS version (1.2 or 1.3). The health-check uses the configured monitor port, pins the configured certificate on TLS, and will not downgrade to HTTP when TLS is configured. Without TLS configuration the loopback-only, credential-free probe supports legacy HTTP/HTTPS autodetection; that is liveness, not identity verification. mTLS remains unimplemented and enabling it refuses startup. No dedicated plaintext redirect listener is available. See [runtime TLS evidence](remediation/measurements/dot-tls/RESULTS.md). See [Configuration](configuration.md) for the mapping and [TLS setup](deployment.md#tls-and-network-connections) for flags.

## Row-level and column-level policies

The SQL executor applies `CREATE POLICY` to an enabled RLS table by command and role. Policy commands are `ALL`, `SELECT`, `INSERT`, `UPDATE`, and `DELETE`. `TO public` applies to all roles, and other values match the authenticated role. PGWire's startup user name is separate from the authenticated role. `USING` also governs new INSERT and UPDATE row values. A separate `WITH CHECK` clause is unavailable. TRUNCATE of an RLS-enabled table is rejected.

### Migrating policies written by earlier builds

A legacy schema can contain `policies` entries without an `action` field. Such entries grant no access in the current evaluator. Restore a trusted backup to a temporary directory. Recover the intended operations and recipients from the original application DDL. Create each policy again under a new name with explicit `FOR` and `TO`, keeping RLS enabled. For example, on an RLS-enabled table `dim`, a policy for an existing role `reader` could be:

```sql
CREATE POLICY read_v2 ON dim FOR SELECT TO reader USING (id = 2);
```

Open the copy again and check expected row visibility and denied writes before migrating other data directories. `DROP POLICY` and `DISABLE RLS` are unavailable in this build. Earlier binaries ignore policy command and role qualifiers and must not be used to serve the migrated data. The [migration regression](../server/internal/core/executor/rls_action_test.go) checks visibility and DELETE behavior after two reopens. Cross-interface security acceptance remains open.

The direct HTTP table-data write endpoint now builds a typed SQL INSERT and executes the same constraint path; targeted CHECK and token-ownership regressions passed. Broader equivalence for all constraints, policies and API encodings remains an acceptance requirement. See [HTTP API](api-reference.md).

## Encryption at rest

The server does not activate TDE from its parsed encryption settings. It refuses startup and the built-in health-check if encryption, catalog encryption or WAL encryption is explicitly enabled, instead of silently creating unencrypted files. The legacy encryption path has a confirmed unsafe rewrite behavior and is unsuitable for protecting evaluation data. See [Encryption](encryption.md) for the offline tool's scope.

## Audit and security endpoints

The audit table validates the stored chain when opened and resumes IDs and hashes from the last valid record. Targeted tests checked reopen, malformed JSON rejection and duplicate ID rejection. Audit privileges, retention atomicity and an external integrity anchor remain beyond those results. See [audit reopen evidence](remediation/measurements/dot-audit-wal/RESULTS.md). The `/admin/security-status` response includes static placeholders and does not report live CI verdicts. With authentication enabled, both `/admin/revoke-token` and `/admin/security-status` require a valid admin token even on loopback; reader/writer receive HTTP 403, missing or invalid token HTTP 401. Revocation is rejected when authentication is disabled (HTTP 403); the read-only status endpoint remains available in disabled-auth development mode. Ordinary-route localhost bypass is unchanged. Do not infer restart persistence or complete object-level RBAC from this check. See [admin-route regression results](remediation/measurements/dot-admin-rbac/RESULTS.md).

Monitor health and readiness are unauthenticated. Metrics use auth when auth is enabled and are subject to configured loopback bypass. Keep the monitor scoped to a trusted network. See [Monitoring](monitoring.md).

## Other boundaries

The SQL parser and parameter paths are exercised by repository tests and fuzz jobs. Use value parameters where supported. COPY and WASM have additional path and execution boundaries, with end-to-end containment still requiring verification. See [SQL Reference](sql-reference.md) and [User-Defined Functions](udf.md).

Code pointers for the connected boundaries are [server main](../server/cmd/vaultdb-server/main.go), [authentication](../server/internal/auth/manager.go), [PGWire startup](../server/internal/protocol/pgwire/handshake.go) and [HTTP routes](../server/internal/httpserver/server.go).
