# Query Optimizer

VaultDB collects statistics with `ANALYZE`. The executor preserves the written JOIN order and can use a hash join when the condition permits it. The regression test `TestJoinOrderAfterAnalyze` checks that changes in statistics preserve results.

## EXPLAIN ANALYZE

Execute the query and show actual execution statistics:

```sql
EXPLAIN ANALYZE SELECT * FROM users WHERE age > 25;
```

Output includes:
- Actual execution time
- Rows matched at each step
- Index hit/miss information

## Selectivity Rules

The optimizer uses MCV and Equi-depth Histograms when available, falling back to default heuristic rules:

| Pattern | Estimation Method | Selectivity Formula |
|---------|-------------------|---------------------|
| Equality (`=`) | MCV Match | `MCV_frequency` |
| Equality (`=`) | Non-MCV / Uniform | `(1 - nullFraction - sum(MCV_freq)) / distinctCount` |
| Range (`>`, `<`) | Equi-depth Histogram | Interpolation across bucket bounds |
| Range (`>`, `<`) | Fallback Heuristic | 30% (0.30) |
| LIKE | Heuristic / Prefix Match | 20% (0.20) |
| AND | Independent Multiplication | `Selectivity(A) * Selectivity(B)` |
| OR | Inclusion-Exclusion | `Selectivity(A) + Selectivity(B) - (A * B)` |

## Caches

The SQL SELECT path bypasses the result cache, including after writes from another session. The parser cache and per-session AST cache retain parsed statements. The AST cache uses exact SQL text after trimming surrounding whitespace, preserves literal case, and bounds the number and total text size of cached entries. Key limits leave the AST allocations outside that byte accounting. See the [cache measurements](remediation/measurements/dot-ast-cache/RESULTS.md) for tested scope.

## Parallel work

Outside explicit transactions, SELECT can distribute filtering and projection across workers. Eligibility depends on the configured thresholds and the query shape. The transaction manager serializes top-level SQL statements even when an individual statement uses multiple workers. Measure performance with the intended schema, settings and data volume.
