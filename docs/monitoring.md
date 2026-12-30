# Monitoring and Metrics

VaultDB exposes metrics in Prometheus format and provides health/readiness endpoints for monitoring.

## Health and readiness

`GET /health` on port 5433 returns `status`, `version`, `uptime_s`, `connections` and `checks`. The corresponding API route on port 8080 returns fewer details when auth is enabled and no token is supplied. Liveness returns HTTP 200 for both `ok` and `degraded`. Use `GET /ready` for readiness. It returns 200 with `{"status":"ready"}` when storage responds and 503 otherwise.

`GET /metrics` is exposed on both ports. Both paths use auth when auth is enabled, subject to the localhost bypass. `GET /dashboard` is on the API port and returns HTML, but its referenced `/dashboard.js` returns 404 in the current executable. The HTML alone does not establish a working interactive dashboard. Use JSON and Prometheus endpoints for evaluation. See [HTTP API](api-reference.md) for routing and [Deployment](deployment.md) for binding.

## Prometheus Metrics

```bash
curl -fsS http://127.0.0.1:5433/metrics
```

For a protected or TLS-enabled monitor, supply the appropriate token and verified HTTPS URL.

### Query Metrics

```
# Total queries by type and status
vaultdb_queries_total{type="select",status="ok"} 12345
vaultdb_queries_total{type="insert",status="ok"} 890
vaultdb_queries_total{type="update",status="ok"} 456
vaultdb_queries_total{type="delete",status="ok"} 123
vaultdb_queries_total{type="ddl",status="ok"} 67
vaultdb_queries_total{type="explain",status="ok"} 89
vaultdb_queries_total{type="transaction",status="ok"} 345
vaultdb_queries_total{type="other",status="ok"} 12

# Error counts
vaultdb_queries_total{type="select",status="error"} 3
vaultdb_queries_total{type="insert",status="error"} 1
```

### Duration Histogram

```
vaultdb_query_duration_seconds_bucket{le="0.001"} 5000
vaultdb_query_duration_seconds_bucket{le="0.005"} 8000
vaultdb_query_duration_seconds_bucket{le="0.01"} 9500
vaultdb_query_duration_seconds_bucket{le="0.025"} 9900
vaultdb_query_duration_seconds_bucket{le="0.05"} 9990
vaultdb_query_duration_seconds_bucket{le="0.1"} 9999
vaultdb_query_duration_seconds_bucket{le="0.25"} 10000
vaultdb_query_duration_seconds_bucket{le="0.5"} 10000
vaultdb_query_duration_seconds_bucket{le="1.0"} 10000
vaultdb_query_duration_seconds_bucket{le="+Inf"} 10000
vaultdb_query_duration_seconds_sum 45.678
vaultdb_query_duration_seconds_count 10000
```

### Percentile Summary

The collector estimates percentiles from recent samples. Check sample counts and actual request timings for acceptance measurements.

```
vaultdb_query_duration_percentile{quantile="0.5"} 0.003
vaultdb_query_duration_percentile{quantile="0.95"} 0.015
vaultdb_query_duration_percentile{quantile="0.99"} 0.045
```

### Gauge Metrics

```
vaultdb_active_connections 5
vaultdb_uptime_seconds 3600
```

### WAL Metrics

```
vaultdb_wal_entries_total 15000
vaultdb_wal_checkpoint_total 120
```

### Index Metrics

```
vaultdb_index_lookups_total{result="hit"} 8500
vaultdb_index_lookups_total{result="miss"} 1500
```

### Storage Row Counts

```
vaultdb_storage_rows{database="mydb",table="users"} 1000
vaultdb_storage_rows{database="mydb",table="orders"} 5000
```

Capped at the collector's table entry budget. Overflow indicated by `vaultdb_storage_rows_overflow 1`.

## Grafana Dashboard

Example Prometheus scrape config for a loopback server with authentication disabled. With auth enabled, configure the scraper's token and applicable TLS verification:

```yaml
scrape_configs:
  - job_name: 'vaultdb'
    static_configs:
      - targets: ['localhost:5433']
    metrics_path: '/metrics'
```

### Useful PromQL Queries

```promql
# Query rate per second
rate(vaultdb_queries_total[5m])

# Error rate
rate(vaultdb_queries_total{status="error"}[5m])

# P99 latency
histogram_quantile(0.99, rate(vaultdb_query_duration_seconds_bucket[5m]))

# Active connections
vaultdb_active_connections

# WAL growth rate
rate(vaultdb_wal_entries_total[5m])

# Index hit ratio
vaultdb_index_lookups_total{result="hit"} / (vaultdb_index_lookups_total{result="hit"} + vaultdb_index_lookups_total{result="miss"})
```

## Log Rotation

VaultDB supports size-based log file rotation:

```go
rotator := logging.NewRotator("vaultdb.log", 100, 5) // 100MB max, 5 backups
```

| Parameter | Default | Description |
|-----------|---------|-------------|
| `maxSizeMB` | 100 | Rotate when file exceeds this size |
| `maxBackups` | 5 | Keep at most this many rotated files |

### Audit Logging

DDL operations are logged as structured JSON:

```json
{
  "timestamp": "2026-07-01T14:30:00Z",
  "type": "ddl",
  "operation": "create_table",
  "database": "mydb",
  "target": "users",
  "detail": "CREATE TABLE users (id INT, name TEXT)"
}
```

## Security status

The `/admin/security-status` API route exposes fixed findings and CI status placeholders together with Go version and uptime. It cannot validate configured security features or report the result of a running scan. See [Security](security.md) and [remediation status](remediation/STATUS.md).
