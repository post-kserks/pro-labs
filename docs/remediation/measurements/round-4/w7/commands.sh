#!/bin/sh
set -u

cd /private/tmp/vaultdb-w7.sZfs7A || exit 1
export GOMAXPROCS=4 GOMEMLIMIT=3GiB GOGC=100 GOWORK=off GOCACHE=/private/tmp/vaultdb-check-go-cache
pattern='^Test(Recovery(RetainsWALOnInvalidConstraintDefinitions|ValidatesConstraintDefinitionsAfterSchemaReplay|KeepsUsableLegacyForeignKeyWithRepeatedChildColumn)|DDLRejectsUnpublishableConstraintDefinitions)$'
go version > go-version.txt
(cd baseline/server && go test -p 2 -count=1 -timeout=90s -run "$pattern" -v ./internal/core/storage ./internal/core/executor) > baseline.log 2>&1
printf 'baseline %s\n' "$?"
(cd server && go test -p 2 -count=1 -timeout=90s -run "$pattern" -v ./internal/core/storage ./internal/core/executor) > after.log 2>&1
recovery_status=$?
printf 'after %s\n' "$recovery_status"
if [ "$recovery_status" -ne 0 ]; then
    exit "$recovery_status"
fi
(cd server && go test -p 2 -race -count=1 -timeout=3m -run 'Test(HeapReplacementRetainsBothGenerationsOnRecoveryFailure|AlterAddConstraintRecoversBothHeapSwapStates|RecoveryRetainsWALOnInvalid.*|RecoveryValidatesConstraintDefinitionsAfterSchemaReplay|RecoveryKeepsUsableLegacyForeignKeyWithRepeatedChildColumn|DDLRejectsUnpublishableConstraintDefinitions|CreateTableConstraintsSurviveRecovery|AlterAddConstraintsValidateExistingRowsAndPreserveHistory)' ./internal/core/storage ./internal/core/executor) > race.log 2>&1
race_status=$?
printf 'race %s\n' "$race_status"
if [ "$race_status" -ne 0 ]; then
    exit "$race_status"
fi
(cd server && go vet -p 2 ./internal/core/parser ./internal/core/storage ./internal/core/executor/commands/ddl) > vet.log 2>&1
vet_status=$?
printf 'vet %s\n' "$vet_status"
exit "$vet_status"
