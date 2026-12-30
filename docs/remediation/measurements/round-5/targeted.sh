#!/bin/bash
# From server on the exact build saved by integration.
set -eu
out=../docs/remediation/measurements/round-5
export GOWORK=off GOMAXPROCS=4 GOMEMLIMIT=3GiB GOGC=100
check_build() {
  python3 ../docs/performance/fingerprint.py | cmp - "$out/integration/before.txt"
}
run() {
  check_build
  echo "$(date -u '+%T') start $1" >>"$out/targeted-status.txt"
  log="$out/$1.log"
  shift
  status=0
  "$@" >"$log" 2>&1 || status=$?
  echo "$(date -u '+%T') end $log exit=$status" >>"$out/targeted-status.txt"
  check_build
  test "$status" = 0
}
if [[ "${1:-}" != resume ]]; then run visibility/race python3 "$out/visibility/check.py" -race -count=3; fi
run w3/ordered python3 "$out/w3/run.py"
run w3/ddl-recheck python3 "$out/w3/run.py" check-ddl
run core-race go test -p 2 -race -v -count=3 -timeout=4m -run '^Test(Recovery(RetainsWALOnInvalidConstraintDefinitions|ValidatesConstraintDefinitionsAfterSchemaReplay|KeepsUsableLegacyForeignKeyWithRepeatedChildColumn|CheckFinalVisibleRows|RestartInsideUndo)|RecoveredNestedInKeepsComparisonErrors|CreateTableConstraintsSurviveRecovery|DDLRejectsUnpublishableConstraintDefinitions|HeapReplacementRetainsBothGenerationsOnRecoveryFailure|AtomicAsync(CrashBoundary|BatchSync|CloseSyncFailure)|CheckPredicates|CheckConstraint.*|IncompleteIntervalReturnsError|CheckpointerWorker.*|CheckpointSyncFailureRetainsWAL|FinalCheckpoint.*|BufferPool_.*|CachePageReportsFailedEviction|WriteBehind(FlushWaitsForInFlightBatch|Concurrent|FailureRemainsObservable|CloseDrainsPending)|TornWrite_.*|AtomicCommitSync|AlterAddConstraints.*)$' ./internal/core/storage ./internal/core/scalar ./internal/core/executor ./internal/core/executor/commands/tx ./internal/core/wal
run clients go test -p 2 -race -v -count=3 -timeout=4m -run '^Test(AcceptanceHTTP.*|HTTPInvalidSQLReleasesOwnedLease|HTTPJSONBeginWriteFailure|HTTPStreamBeginFlushFailure|HTTPDrainJoinsHandlerAfterTimeout|AcceptanceEmbeddedInterruptedStatementPreservesTx|QueryParamPlaceholderInsideString|HTTPLeaseDisconnectDuringCommit|HTTPTransactionReleasesPoolLease|TransactionLeaseBoundToBearer|HTTPCommitSync|EmbeddedCommitSync|EmbeddedCommitInterrupted|EmbeddedTransactionLifecycle|PGWireCommitDurability|PGWireExtendedTransactionControl|PGWireCommitDisconnect|PGWireCommitSync|PGWireExecParamsRejectsInvalidDMLParameters|AcceptancePGWireExtendedRollbackWAL)$' . ./internal/httpserver ./internal/protocol/pgwire
check_build
echo FINGERPRINT_MATCH >>"$out/targeted-status.txt"
