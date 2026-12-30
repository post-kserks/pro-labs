# Configuration

Pass `-config PATH` to read YAML. Defaults are used when the flag is omitted or the specified path cannot be read by the initial existence check. The binary applies its supported environment overrides, then explicit CLI address and data flags take precedence. [vaultdb.yaml.example](../vaultdb.yaml.example) is the sample for Compose.

## Local YAML example

```yaml
server:
  host: 127.0.0.1
  port: 5432
  http_port: 8080
  monitor_port: 5433
  max_request_size_bytes: 67108864
  max_rows: 1000000
  query_timeout_sec: 30
  live_queries:
    buffer_size: 256
    drop_policy: drop
    block_timeout_s: 5
storage:
  engine: page
  data_dir: ./data
  buffer_pool_pages: 16384
auth:
  enabled: true
  localhost_bypass: false
```

Set `VAULTDB_AUTH_SECRET` and `VAULTDB_API_TOKENS` before using this example. The example disables localhost bypass so local tests must authenticate.

## Active server options

| YAML | Default | Runtime |
| --- | --- | --- |
| `server.host`, `port`, `http_port`, `monitor_port` | `127.0.0.1`, 5432, 8080, 5433 | Bind address, PGWire, HTTP API and monitor |
| `server.max_request_size_bytes` | 64 MiB | Limits JSON HTTP request bodies; PGWire uses its own framing limits |
| `server.max_rows`, `query_timeout_sec` | 1,000,000, 30 seconds | HTTP executor settings applied to each request |
| `server.max_prepared_statements` | 1,000 | HTTP executor session setting, distinct from PGWire portals |
| `server.allowed_origins` | Empty | Explicit HTTP CORS allowlist |
| `server.rate_limit_rps`, `rate_limit_burst` | 100, 200 | HTTP per-IP token bucket |
| `server.shutdown_timeout_sec` | 30 seconds | Server main's shutdown wait |
| `server.live_queries` | Buffer 256, policy `drop`, timeout 5 seconds | Broadcast buffer and `drop`/`block`/`evict` behavior; the binary also uses the buffer size as the subscription limit |
| `storage.engine` | `page` | The binary always uses page storage. The loader accepts the legacy `json` value for compatibility |
| `storage.data_dir`, `buffer_pool_pages` | `./data`, 16,384 | Data root and buffer capacity in pages |
| `auth.enabled`, `localhost_bypass` | true, true | Authentication and trusted loopback behavior |
| `auth.rate_window_seconds`, `max_fails`, `block_for_seconds` | 60, 10, 300 | Authentication failure tracking |
| `audit.verify_interval_sec` | 300 | Verifier interval for the audit table |
| `ai.endpoint`, `model`, `api_key` | Empty | Full URL for embeddings, its model name and optional HTTP key |
| `ai.provider`, `cache_enabled`, `cache_size` | Empty, false, zero | Provider label and optional cache settings; see the [embedding cache limits](ai.md#embedding-cache) |

## Parsed or experimental settings

- Nested `server.tls.enabled`, `cert_file`, `key_file`, `min_version` and `enforce` are applied to the HTTP API, monitor and PGWire. Explicit certificate/key flags override the respective YAML paths. An incomplete/invalid pair or an explicitly missing configuration file fails startup before storage or listeners are opened. `redirect_http` is passed to the HTTP middleware, but there is no separate plaintext redirect listener.
- `auth.require_tls_for_token` requires configured TLS when authentication is enabled and rejects plaintext PGWire startup before the password exchange. HTTP rejects token-bearing plaintext requests. mTLS is not implemented in the executable: `auth.mtls_enabled: true` explicitly refuses startup rather than silently ignoring the security request. See [Security](security.md).
- `server.max_connections`, `tcp_keepalive_sec` and `tcp_idle_timeout_sec` are parsed but are not wired into the PGWire listener by the binary.
- `storage.result_cache_size` and `storage.result_cache_ttl_seconds` are parsed and passed to HTTP sessions. The SQL result cache is disabled during stabilization.
- The `encryption` block is parsed but does not activate at-rest encryption. The server and its health-check reject `enabled: true`, `encrypt_catalog: true`, or `encrypt_wal: true` explicitly before opening storage or listeners. With all three false (the default), the ordinary unencrypted server remains available; scope and key-source settings alone do not enable encryption. The current CLI and risks are in [Encryption](encryption.md).
- Audit archive settings are parsed but the server does not configure an archive writer from them.
- The server launches the page checkpointer at a 30-second interval and starts an autovacuum worker with a fixed 0.2 threshold and one-minute delay. There are no YAML sections for those workers in the server loader.
- Cluster settings have no supported runtime. Raft and two-phase commit are disconnected prototypes.

## CLI flags

| Flag | Default | Purpose |
| --- | --- | --- |
| `-host` | `127.0.0.1` | Bind address shared by the listeners |
| `-port` | 5432 | PGWire |
| `-http-port` | 8080 | HTTP API |
| `-monitor-port` | 5433 | HTTP monitor and the health-check target port |
| `-data` | `./data` | Data directory |
| `-config` | Empty | YAML path |
| `-tls-cert`, `-tls-key` | Empty | Certificate and private key paths passed to HTTP and PGWire |
| `-health-check` | false | Probe loopback monitor and exit |

## Environment variables

| Variable | Purpose |
| --- | --- |
| `VAULTDB_HOST`, `VAULTDB_PORT`, `VAULTDB_HTTP_PORT`, `VAULTDB_MONITOR_PORT` | Address and ports |
| `VAULTDB_DATA_DIR`, `VAULTDB_BUFFER_POOL_PAGES` | Data path and buffer capacity |
| `VAULTDB_LOG_LEVEL` | Log verbosity |
| `VAULTDB_AUTH_ENABLED`, `VAULTDB_AUTH_SECRET` | Authentication toggle and required secret when enabled |
| `VAULTDB_API_TOKENS` | Comma-separated raw tokens; the server gives each startup token the admin role |
| `VAULTDB_AI_API_KEY` | Key for embedding endpoint |
| `VAULTDB_MTLS_ENABLED`, `VAULTDB_MTLS_CA_FILE` | Override parsed mTLS settings; enabling mTLS refuses startup until listener integration exists |
| `VAULTDB_ENCRYPTION_PASSPHRASE` | Read by the offline encryption CLI in applicable modes |

The YAML loader validates known settings such as port ranges, distinct ports, configured TLS versions, buffer values and allowed drop policies. An accepted key can still be inactive at runtime. See [the configuration loader](../server/internal/config/config.go) and [server main](../server/cmd/vaultdb-server/main.go) for their respective boundaries.

## Session Durability (`synchronous_commit`)

VaultDB supports tuning transaction commit durability via the `synchronous_commit` session variable:

- **Options**: `'on'`, `'off'`
- **Default**: `'on'`
- **Behavior**:
  - `synchronous_commit = 'on'`: Transactions wait for synchronous WAL `fsync` before returning success.
  - `synchronous_commit = 'off'`: Transactions may acknowledge before WAL synchronization. Acknowledged changes can be lost after a crash; this path has no bounded loss window. See [WAL](wal.md).

Usage:
```sql
SET synchronous_commit = 'off';
```
