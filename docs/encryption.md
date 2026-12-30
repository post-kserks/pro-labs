# Encryption Components

VaultDB 2.1 has experimental storage encryption components and an offline CLI. The standalone server parses an `encryption` YAML section but does not attach it to the active page engine or WAL. Startup and the built-in health-check reject any explicit `encryption.enabled: true`, `encryption.encrypt_catalog: true` or `encryption.encrypt_wal: true` before opening storage or listeners. Leaving these flags false starts the ordinary unencrypted server; `default_scope` and `key_source` alone do not enable encryption. The legacy TDE rewrite path has a confirmed unsafe nonce reuse issue. SQL syntax and tool success do not establish that the database, its WAL, historical versions or backups are encrypted.

## Offline CLI status

```bash
mkdir -p build
(cd server && go build -o ../build/vaultdb-encrypt ./cmd/vaultdb-encrypt)
./build/vaultdb-encrypt status -database ./data
```

The program includes `init`, `status`, `generate-key`, `migrate`, `rotate-kek` and `rotate-dek`. Use the source and tests to inspect the command surface. Exercise mutating commands only on disposable offline data pending migration and recovery acceptance.

[Encryption CLI](../server/cmd/vaultdb-encrypt/main.go), [CLI tests](../server/cmd/vaultdb-encrypt/main_test.go), [runtime wiring](../server/cmd/vaultdb-server/main.go) and [Security](security.md).
