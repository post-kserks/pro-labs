# VaultDB Enterprise Deployment Considerations

VaultDB 2.1 is experimental single-node software. Raft and 2PC are disconnected prototypes. Multiple server processes do not provide shared database availability. Use [Deployment](deployment.md) for controlled evaluation and [remediation status](remediation/STATUS.md) for the outstanding release gates.

## Resource sizing and runtime tuning

Measure the intended dataset and peak load before sizing. The Go runtime settings `GOGC` and `GOMEMLIMIT` may change GC frequency, peak heap and CPU overhead. `GOMEMLIMIT` is a soft runtime memory target. Measure process RSS, filesystem cache and container limits separately.

The storage setting `storage.buffer_pool_pages` specifies page capacity. Its default of 16,384 8 KiB pages represents 128 MiB of page data, before buffer metadata and other memory. Use the same workload, cache condition and WAL durability settings when comparing runs. See [Configuration](configuration.md) and [monitoring metrics](monitoring.md).

## Orchestration

Keep one server process per data directory. In an orchestrator, use a single instance with an exclusive volume. For readiness, request `/ready` on port 5433. Use an HTTP or HTTPS probe consistent with the server's flags. Use the same -config for a built-in TLS health check that pins the configured certificate. The legacy port-only check is a credential-free liveness probe, not certificate identity verification. Restrict access to all three listeners and use the explicit token configuration in the [deployment guide](deployment.md#native-process).

No Helm chart or validated Kubernetes manifest is shipped. Container startup, privileges, storage attachment and restart behavior require validation on the intended platform.

## Security and operations

[Security](security.md) describes the runtime limits of TLS, auth, RLS, audit and at-rest encryption. The current build is unsuitable for public exposure or sole-copy critical data. [Backup and Restore](backup.md) describes offline archive creation and recovery into a separate directory. [WAL and Recovery](wal.md) covers the local log and how to preserve recovery evidence.
