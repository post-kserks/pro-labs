# VaultDB 2.1: administrative HTTP authorization (CR-14 / R1, 30.12.2026)

Independent local fix, working tree check. Test server and disposable synthetic tokens only; no real user tokens or running instance modified.

## Reproduction

[before.log](before.log). The two administrative routes authenticated requests but did not check role. On the non-loopback test address a reader and writer received 200, and the reader revoked the synthetic victim token. On IPv4 and IPv6 loopback, localhost bypass admitted requests with missing/invalid token, reader and writer. Revocation with `auth.NewDisabled()` panicked on a nil map and HTTP panic recovery emitted 500.

## Fix

- `server/internal/auth/manager.go`: explicit `AdminMiddleware` sharing the normal authentication, revoked-token checks and rate limiter; skips ordinary localhost bypass on privileged routes and requires the authenticated role to be admin. Valid non-admin returns 403; missing/invalid token 401.
- `server/internal/httpserver/server.go`: mount both /admin routes with admin middleware; preserve JSON Content-Type policy.
- `security_handler.go`: reject mutation when auth is disabled instead of calling an uninitialized manager; the read-only status endpoint remains available with auth disabled, as before. Ordinary-route localhost bypass is unchanged.
- `admin_rbac_test.go`: 30 combinations (3 network addresses × 2 routes × 5 credential classes), verify denied requests leave the victim token valid and admin revokes it; additional disabled-auth mutation scenario. No actual external request or token was used.

## Verification

Go 1.26.10, M4, `GOWORK=off GOMAXPROCS=4 GOMEMLIMIT=3GiB GOGC=100`, [fingerprint](fingerprint.txt).

| Check | Result |
| --- | --- |
| `go test -p 2 -race ./internal/httpserver -run '^Test(AdminRoutesRequireAuthenticatedAdmin\|AdminRevokeDisabledAuth\|HandleRevokeToken\|HandleSecurityStatus\|JSONEndpointsRejectNonJSONContentType\|NewRespectsConfiguredLocalhostBypass\|HTTPEnforcesRBAC)' -count=3 -v -timeout=90s` | [PASS](after-race.log), 4.362s |
| `go test -p 2 -count=1 -timeout=3m ./internal/auth ./internal/httpserver` | [PASS](packages.log), 1.329s and 30.412s |
| `go vet -p 2 ./internal/auth ./internal/httpserver` | [PASS](vet.log) |
| `git diff --check` targeted files | PASS |

This is a route authorization fix, not full CR-14/R1/Q1. Statement/action normalization, transaction permissions, object-level GRANT/REVOKE and restart persistence, nested SQL, COPY/HISTORY, ordinary-route localhost bypass in public deployment and static security-status reporting remain open. No full post-change integration performed; rerun on unified fingerprint.
