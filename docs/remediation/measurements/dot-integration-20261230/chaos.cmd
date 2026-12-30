go test -p 2 -tags chaos -count=3 -run ^TestChaosCrashRecovery$ -v -timeout=2m ./cmd/vaultdb-server
