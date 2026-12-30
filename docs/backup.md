# Backup and Restore

The `vaultdb-backup` CLI archives files under `pagedb/` and `wal/` as gzip-compressed tar. It copies files directly from disk. Stop the instance and wait for it to exit before creating an archive. Archive a trusted, disposable database during an evaluation and verify it by restoring to a new directory and opening that copy.

## CLI

From the checkout root:

```bash
mkdir -p build
(cd server && go build -o ../build/vaultdb-backup ./cmd/vaultdb-backup)
./build/vaultdb-backup -mode backup -data ./data -output backup.tar.gz
restore_dir="$(mktemp -d)"
./build/vaultdb-backup -mode restore -data "$restore_dir" -output backup.tar.gz
```

`-output` specifies the archive path in both modes. Keep the archive and restored directory separate from the original instance. Startup recovery may update the restored copy. Run representative queries on the restored copy before relying on it.

## Scope and limits

- The archive omits server configuration, external certificates, secrets, and other files outside `pagedb/` and `wal/`.
- Restore accepts a nonexistent or empty directory with trusted ancestors; a populated directory, file, or symlink is rejected. Extraction uses a private sibling staging directory and root-confined file operations, rejects absolute/traversal paths, duplicate entries and special file types, checks the complete tar payload and gzip checksum, and publishes the extracted directory only after successful validation. A pre-created empty destination is removed immediately before publication (portable directory rename), so do not modify the parent or destination concurrently.
- The existing 1 GiB per-file limit is explicit for both backup and restore; larger files are rejected instead of truncated. Keep archives outside `pagedb/` and `wal/`. A failed backup leaves a previous archive unchanged. This is format/integrity validation, not cryptographic authentication, complete database validation or protection from total disk exhaustion.
- Online backups, atomic replacement of a populated destination and point-in-time recovery have open acceptance criteria. The transaction log and retained row histories serve different purposes. See [WAL and Recovery](wal.md).
- The backup package is internal to the server module. The CLI is the available interface for external callers.

The [backup CLI tests](../server/cmd/vaultdb-backup/main_test.go) and [archive tests](../server/internal/backup/backup_test.go) use temporary directories. The current release checks are in [remediation status](remediation/STATUS.md).
