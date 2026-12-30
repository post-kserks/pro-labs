# VaultDB Deployment Guide

VaultDB 2.1 is experimental single-node software. Use the examples for a controlled evaluation. See [remediation status](remediation/STATUS.md) for the current correctness and recovery gates and [Security](security.md) for security boundaries.

## Native process

Follow [Installation](installation.md) for the build and [Quick Start](quickstart.md) for a disposable loopback instance.

To evaluate token authentication, use a local configuration file:

```yaml
server:
  host: 127.0.0.1
auth:
  enabled: true
  localhost_bypass: false
```

Pass it with `-config ./vaultdb.yaml`, set a nonempty `VAULTDB_AUTH_SECRET`, and set `VAULTDB_API_TOKENS` to a comma-separated list of raw tokens. All startup tokens carry admin permissions. See [Configuration](configuration.md) for precedence and defaults.

## Docker Compose

Compose mounts `./vaultdb.yaml` and requires both auth environment variables during interpolation. In a fresh checkout, create the mounted file:

```bash
test -e vaultdb.yaml || cp vaultdb.yaml.example vaultdb.yaml
docker compose config --quiet
docker compose up -d --build
curl -fsS http://127.0.0.1:5433/ready
```

Set `VAULTDB_AUTH_SECRET` and `VAULTDB_API_TOKENS` in the environment or an untracked `.env` file before running Compose. Use `auth.localhost_bypass: false` when testing tokens. The supplied Compose file binds the host's default PGWire and API ports to loopback and always publishes the monitor on loopback. The named volume stores the database. `docker compose down` stops the instance. `docker compose down -v` also removes the data volume.

The current Dockerfile uses a floating Go builder tag and starts its runtime process without a `USER` directive. Compose configuration validates; image build and container runtime remain open because the local Docker engine was unavailable. The HTTP server serves incomplete inline dashboard HTML; its referenced JavaScript route is missing. The separate React frontend in `server/internal/httpserver/web` can be built with `npm ci` and `npm run build`, but the server root is not configured to serve that build.

## TLS and network connections

For HTTP and PGWire, set nested `server.tls.enabled`, `cert_file`, `key_file`, `min_version` and `enforce` in YAML, or use both `-tls-cert` and `-tls-key`. The API and monitor listen on HTTPS; `enforce: true` requires TLS for PGWire before authentication. Run `vaultdb-server -config PATH -health-check` against the configured monitor; it pins the configured certificate. When calling health-check with only an explicit monitor port, legacy local HTTP/HTTPS autodetection is a liveness probe. Explicit mTLS requests fail startup pending implementation. Use `curl --cacert PATH https://HOST:5433/ready` with a certificate-valid hostname for remote verification. See [Security](security.md).

The monitor serves unauthenticated health and readiness. Other monitor access depends on the route and auth mode. See [Monitoring](monitoring.md) for the paths and metric interpretation.

## Backup and recovery

Stop the instance before taking a file archive. Follow [Backup and Restore](backup.md) and rehearse recovery into a new data directory. [WAL and Recovery](wal.md) explains the commit and crash-recovery limits.
