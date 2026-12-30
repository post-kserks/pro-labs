# PF11 / PF28 — HTTP session lease remediation, 2026-12-29

Scope: local check working tree after backup snapshot 1a4313cd. No main/check ref change or publication. This is a separate verified implementation increment, not full Q1/Q2 acceptance.

## Reproduced before changes
- Duplicate return to SessionPool: Active=-1, Idle=2 for a single returned session; two callers could receive the same session.
- Factory returning nil accepted as success and leaked a reserved slot.
- Shutdown during factory creation returned a newly created session after the pool closed.
- The second /api/batch and /api/query/stream query returned 3 rows despite max_rows=2.
- A cancelled HTTP request waiting behind the publication barrier failed to release its lease in JSON, batch and SSE.

The new TestLease* and TestHTTPLease* tests failed on the original code (go test -p 2 ./internal/pool ./internal/httpserver -run 'TestLease|TestHTTPLease' -count=1 -timeout=40s).

## Changes
- internal/pool/pool.go: explicit checked-out session tracking under the existing mutex; duplicate/foreign return must not alter accounting, failed creation and concurrent close release reservation, request context detached before enqueue.
- internal/core/executor/session.go: Reset clears request context and previous username along with existing role, token, DB, variables, prepared statements and transaction state.
- internal/httpserver/server_handlers.go: central request execution applies the configured MaxRows and timeout on every lease, binds authorization and the HTTP request context only for the statement, then detaches context before return to the pool. Used for JSON, batch, SSE and related HTTP handlers.
- internal/pool/lease_regression_test.go, internal/httpserver/session_lease_test.go, internal/httpserver/commit_disconnect_test.go: regression tests, including first/reused lease, context cancellation, timeouts, state cleanup, WAL Sync during real loopback client disconnect for explicit/autocommit JSON and SSE.
- internal/httpserver/server_test.go: changed the existing live-SSE test harness to cancel after the first Flush, instead of before execution; retained authenticated payload assertion. A cancelled request must no longer execute its initial SQL.

## Evidence at 22:48 MSK
Apple M4, Go 1.26.10, GOMAXPROCS=4; tests use temporary databases.
- Targeted ordinary tests for pool/HTTP PASS.
- `go test -p 2 -race ./internal/pool ./internal/httpserver -run 'TestLease|TestHTTPLease|TestPerformanceAuditSessionSweeperSpin|TestSessionPoolSweepDuringClose|TestSessionPoolConcurrentAccess|TestHTTPCommitSync' -count=3 -timeout=3m`: both packages PASS.
- After improving network and live-SSE fixture: `go test -p 2 -race ./internal/httpserver -run 'TestLiveQueryStreamsWithToken|TestHTTPLeaseDisconnectDuringCommit' -count=3 -timeout=90s`: PASS.
- `go test -p 2 ./internal/pool ./internal/httpserver -count=1 -timeout=90s`: PASS (pool 0.160s, HTTP 25.777s).
- `go vet ./internal/pool ./internal/httpserver ./internal/core/executor`: PASS. `git diff --check` for modified production and existing test files: PASS.
- PF11 CPU profile: 1.01 s, 0 CPU samples; all five queue scenarios PASS. Original audit had 850/900 ms CPU samples in sweeper stack. This establishes no spinning observed on the fixture, not a general throughput claim.
- HTTP lost reply tested on loopback: client cancellation after actual WAL Sync has entered the barrier doesn't allow early lease release; after releasing Sync, a freshly rented session sees exactly one committed row. Covers HTTP JSON/SSE with explicit/autocommit. PGWire, embedded Go, disk failure + disconnect, restart after lost replies still require remaining A3/W4 acceptance.
- Full executor package is NOT green: TestCTEMaterializationCleansUpAfterErrors/temp_insert (expected physical insert error no longer present after local CTE) and TestRLSNonRecursiveNestedPolicies (empty result). Reproduced both on the pre-change backup 1a4313cd using git archive into an isolated temporary directory and the same targeted test command; they predate this change. Preserve for S4/PF07 owner, do not relax tests without a new semantic oracle.

## State
PF11: tested bounded sweep, concurrent Get/Put/Close, duplicate return, creation failure/close and absence of spin on profile. PF28: tested server limit equivalence, configured timeout after reuse, cancellation while waiting, state and HTTP commit path in stated scenarios. Broader performance comparison, independent acceptance and complete Q1/Q2 are still pending. No claim of production readiness.
