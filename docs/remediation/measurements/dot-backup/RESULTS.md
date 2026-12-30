# VaultDB 2.1: CR-07 · archive backup/restore safety (30.12.2026)

Local working tree check, offline temporary database fixtures, no publication. Scope: the archive layer, not online snapshots or PITR.

## Reproduced before changes

[before.log](before.log) records three link escapes (symlink ancestor, symlink root, hard link; existing leaf symlink was already refused), six invalid/incomplete archive scenarios that were accepted or exposed partial output (traversal, absolute path, duplicate, unsupported link, bad gzip CRC, truncated gzip trailer), oversized header without explicit rejection, and loss of a previous backup on failure. All outside-path sentinels were disposable fixtures. The 1 GiB + 1 byte header has no body, so it is a rejection test, not a 1 GiB restore measurement.

## Changes

- `server/internal/backup/restore.go`: restore only into absent/empty destination; private sibling staging, `os.OpenRoot`, local normalized paths and duplicate detection, regular files exclusively created, full tar size and gzip CRC validation, explicit 1 GiB per-file cap, sync/close before publication. Reject symlinks, hardlinks and other special archive types. A pre-created empty target is removed just before directory rename (Go on macOS cannot replace an existing directory); failure attempts to recreate the empty target. No partial extracted tree is published on archive error. Caller must control the parent directory and avoid concurrent modifications.
- `backup.go`: temporary archive in destination's directory; propagate tar/gzip Close, file Sync/Close failures and publish by rename only on successful completion. Retain prior archive on failed backup; reject special source files, oversized files and output inside source trees; preserve empty directories. Offline source only; this does not establish a consistent live snapshot.
- Documentation and CR-07 status updated. The working implementation, archived format and 1 GiB limit remain compatible with valid existing archives within that limit; larger entries now return an error instead of being silently truncated.

## Reproducible checks

Run from server: `GOWORK=off GOMAXPROCS=4 GOMEMLIMIT=3GiB GOGC=100`. Go 1.26.10, M4. [Source fingerprint](fingerprint.txt).

| Check | Result |
| --- | --- |
| `go test -p 2 -race ./internal/backup -count=3 -v -timeout=90s` | [PASS](final-race.log), 1.742 s; 16 targeted safety scenarios per repetition, existing round trip and fuzz seeds also pass |
| `go test -p 2 -count=1 -timeout=3m ./internal/backup ./cmd/vaultdb-backup` | [PASS](final-cli.log), 0.323 s + 1.987 s, CLI built and exercised |
| `go test -p 2 -race -v -run '^TestKillDuringBackupCreation$' -count=3 -timeout=2m ./internal/core/storage` | [PASS](storage.log), 8.448 s, 500 rows recovered each time; existing named test simulates restart but does not SIGKILL during publication |
| `go vet -p 2 ./internal/backup ./cmd/vaultdb-backup` | [PASS](vet.log) |
| `go test -p 1 ./internal/backup -run '^$' -fuzz '^FuzzBackupRestore$' -fuzztime=10s -parallel=1 -timeout=40s` | [PASS](fuzz.log), 12,874 executions, 1 new interesting input, short sample only |
| `git diff --check -- server/internal/backup` | PASS |

The intermediate [after.log](after.log) records macOS failure replacing an existing empty directory, which the final implementation addressed; no results hidden.

## Remaining acceptance

This closes the demonstrated archive extraction defects, not the entire security/backup acceptance. A separate verified procedure is required for live backups, cryptographic integrity/authentication, bounded aggregate uncompressed size and entry count, real disk-full and forced flush error injection, process/power failure at publication, directory fsync, backup format migration/large-file policy and actual SQL validation before trusting restored data. Full Q1/R1/Q2 unchanged; repeat integration on the current unified source fingerprint before acceptance.
