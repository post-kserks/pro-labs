package main

import (
	"fmt"

	"vaultdb/internal/config"
)

// At-rest encryption isn't wired into server startup. Refuse explicit
// requests before opening any storage or listeners rather than silently
// creating plaintext data. Do not select the legacy deterministic-nonce TDE
// path as a substitute: its rewrite safety and on-disk migration are unverified.
func validateRuntimeEncryption(cfg config.EncryptionConfig) error {
	switch {
	case cfg.Enabled:
		return fmt.Errorf("encryption.enabled: runtime at-rest encryption is not supported; refusing requested configuration")
	case cfg.EncryptCatalog:
		return fmt.Errorf("encryption.encrypt_catalog: runtime catalog encryption is not supported; refusing requested configuration")
	case cfg.EncryptWAL:
		return fmt.Errorf("encryption.encrypt_wal: runtime WAL encryption is not supported; refusing requested configuration")
	default:
		return nil
	}
}
