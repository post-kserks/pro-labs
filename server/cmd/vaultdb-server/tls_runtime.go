package main

import (
	"crypto/tls"
	"fmt"

	"vaultdb/internal/config"
	"vaultdb/internal/protocol/pgwire"
)

// resolveRuntimeTLS applies explicit CLI certificate overrides to an enabled
// YAML configuration, or enables TLS when both CLI paths are supplied. Validate
// before starting any listener, including the HTTP monitor.
func resolveRuntimeTLS(cfg *config.Config, certFlag, keyFlag string, certSet, keySet bool) (string, string, *tls.Config, error) {
	if cfg.Auth.MTLSEnabled {
		return "", "", nil, fmt.Errorf("mTLS is not wired into the server listeners; refusing requested mTLS configuration")
	}
	cert, key := "", ""
	if cfg.Server.TLS.Enabled {
		cert, key = cfg.Server.TLS.CertFile, cfg.Server.TLS.KeyFile
	}
	if certSet {
		cert = certFlag
	}
	if keySet {
		key = keyFlag
	}
	requested := cfg.Server.TLS.Enabled || certSet || keySet || cfg.Server.TLS.Enforce
	if requested && (cert == "" || key == "") {
		return "", "", nil, fmt.Errorf("TLS requires both certificate and private key")
	}
	if cfg.Auth.RequireTLSForToken && envBool("VAULTDB_AUTH_ENABLED", cfg.Auth.Enabled) && !requested {
		return "", "", nil, fmt.Errorf("auth.require_tls_for_token requires configured TLS")
	}
	tlsCfg, err := pgwire.LoadTLSConfig(cert, key)
	if err != nil {
		return "", "", nil, err
	}
	if tlsCfg != nil && cfg.Server.TLS.MinVersion == "1.3" {
		tlsCfg.MinVersion = tls.VersionTLS13
	}
	return cert, key, tlsCfg, nil
}
