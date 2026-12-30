# VaultDB 2.1: CR-05 TLS runtime configuration (30.12.2026)

Local working tree check, M4 / macOS / Go 1.26.10, temporary certificate, synthetic token and temporary database, ephemeral loopback ports. No production service or repository refs touched.

## Evidence before

[before.log](before.log): real built server configured with YAML enabled/enforce/min_version 1.3: both API and monitor served plaintext 200, HTTPS and PGWire TLS rejected, plaintext PGWire accepted. Built-in health-check ignored configured monitor port. Previous CLI TLS monitor also returned 400 to plaintext health probe (round-4 smoke evidence).

## Changes

- `cmd/vaultdb-server/main.go` / `tls_runtime.go`: explicit config file failure is fatal, validated certificate/key resolved before any storage or listener startup. Nested YAML TLS settings applied to both HTTP listeners and PGWire; CLI overrides certificate paths individually. Incomplete/invalid key pair fails closed. HTTP/PGWire minimum TLS version consistent. `auth.require_tls_for_token` with enabled authentication requires TLS; plaintext startup rejected before password challenge; `server.tls.enforce` rejects plaintext PGWire with or without auth.
- `internal/protocol/pgwire/{server,query,handshake}.go`: enforce TLS before password authentication, reject an incomplete key pair. HTTP Start also rejects an incomplete pair.
- `health.go`: use configured monitor port; pin configured TLS leaf certificate, no plaintext fallback with known TLS config. Legacy credential-free loopback probe tries HTTPS on non-200 or transport error, without remote identity validation.
- mTLS integration is not implemented: explicitly requested mTLS causes startup refusal rather than false assurance. No separate plaintext redirect listener is implemented (existing HTTP middleware is wired). Updated current installation/configuration/security documentation and sample YAML. Historical round-4 logs unchanged.

## Tests

`GOWORK=off GOMAXPROCS=4 GOMEMLIMIT=3GiB GOGC=100`. [Final fingerprint](fingerprint.txt).

| Check | Result |
| --- | --- |
| `go test -p 2 -race -v -run '^TestTLSRuntime' -count=3 -timeout=90s ./cmd/vaultdb-server` | [PASS](runtime-final-race.log), 6.201s: two real-server modes (TLS enforce; auth requires TLS), HTTPS/API/monitor, PGWire TLS 1.3 and actual SELECT, TLS 1.2 and plaintext denied, admin token/no-token/plaintext negative checks, configured/legacy health checks, wrong certificate pin rejected, five invalid startup scenarios fail before opening data directory. Test harness has race; subprocess is an ordinary build. |
| `go test -p 2 -race -v -count=3 -timeout=40s ./internal/protocol/pgwire -run '^TestHandshakeRequireTLSRejectsBeforePassword$'` | [PASS](pre-auth-race.log), 1.336s: plaintext header yields FATAL, callback not invoked, no password request. |
| `go test -p 2 -count=1 -timeout=3m ./cmd/vaultdb-server ./internal/protocol/pgwire ./internal/httpserver ./internal/config` | [PASS](packages.log), 2.112s, 5.387s, 31.459s, 0.253s. |
| `go test -p 2 -race -short -count=1 -timeout=3m ./cmd/vaultdb-server ./internal/protocol/pgwire ./internal/httpserver ./internal/config` | [PASS](packages-race.log), 2.980s, 6.829s, 33.912s, 1.257s. (Full package series precede only two final test additions/expansions; no production changes afterward.) |
| `go vet -p 2 ./cmd/vaultdb-server ./internal/protocol/pgwire ./internal/httpserver ./internal/config` | [PASS](vet.log); vet rerun for final test edits. |

Intermediate [after.log](after.log) failed scanning SELECT's existing text OID into integer Go destination; final tests scan exact text "1" to prove transport, not type fidelity. The test does not declare PGWire type compatibility completed.

## Remaining

CR-05 is partially addressed: mTLS client CA verification and trust/rotation, dedicated redirect listener, independent certificate chain policy, real Docker/psql/other SDKs, broad restart and load/security acceptance remain open. No full Q1/Q2/R1 closure; run full unified integration on the current fingerprint. Existing optional plaintext PGWire remains deliberate when no require/enforce setting applies, even if a cert pair is supplied. Do not treat legacy health autodetection as authentication.
