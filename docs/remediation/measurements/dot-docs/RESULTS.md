# R1 · Documentation final local audit, VaultDB 2.1 (30.12.2026)

Scope: current check working tree on Apple M4 / macOS; actual local builds and disposable databases; no production data, Git ref changes, publication, dependency installation or CI workflow dispatch. Earlier results are preserved, not reinterpreted as current passes.

## SQL examples

All fenced SQL in active top-level guides, README/ARCHITECTURE/CONTRIBUTING and client README files, plus executable examples in the Functions table, are enumerated by [sql_audit.py](sql_audit.py). The script splits statements outside quotes/comments/dollar bodies and preserves trigger blocks. Its generated [sql-final.json](sql-final.json) is the explicit list. The [parser overlay](parser_audit_test.go.txt) and [executor overlay](executor_audit_test.go.txt) run only as temporary tests; nothing is added to production parser or executor.

- [Initial parse audit](parser-before.log): 240/264 parsed, 24 rejected, including unsupported precision/scale, exponent literal, ARRAY/ENUM syntax, unsupported RETURNS TABLE, interval/partition forms, MERGE aliases and indexing syntax. [Additional function-table audit](parser-current3.log) exposed eight more rejected expressions.
- [Initial runtime audit](executor-initial.log) revealed ARRAY/ENUM write failures, same-column index conflicts, missing procedure argument binding, NULL JSON predicate errors, and rows returning ERR despite an otherwise successful call. The intermediate series are preserved.
- [Final syntax](parser-final.log): **384/384 parsed**. [Final execution](executor-final.log): **371 completed**, **1 expected VARCHAR rejection**, **12 deferred** (AI provider, WASM module and privileged placeholders KILL/REVOKE); **0 unexpected errors**, **52 explicit expected-value assertions** (including tolerance for approximate numerics). Each block uses a fresh temporary database and fixtures for the documented schema; no ERR result cells accepted. This proves execution of the listed examples, not exhaustive SQL semantics, durability, RLS, or performance. The twelve deferred examples are explicitly identified in the log; parser acceptance is not execution acceptance.

Updated data types, functions, SQL reference, indexes, UDF, README and other current guides. Unsupported SQL is named plainly rather than advertised. Example outputs and fixture preconditions are corrected. Existing negative/diagnostic cases are retained in logs instead of hiding them.

### Reproduce

From repository root, set O to this directory; create overlay files (absolute path mappings for this checkout, not portable without regeneration):
```bash
O="$PWD/docs/remediation/measurements/dot-docs"
python3 "$O/sql_audit.py" > "$O/sql-final.json"
python3 -c 'from pathlib import Path; import json,sys; p=Path(sys.argv[1]).resolve(); d=Path.cwd(); print(json.dumps({"Replace":{str(d/"server/internal/core/parser/documentation_audit_test.go"):str(p/"parser_audit_test.go.txt")}}))' "$O" > "$O/parser-overlay.json"
python3 -c 'from pathlib import Path; import json,sys; p=Path(sys.argv[1]).resolve(); d=Path.cwd(); print(json.dumps({"Replace":{str(d/"server/internal/core/executor/documentation_audit_test.go"):str(p/"executor_audit_test.go.txt")}}))' "$O" > "$O/executor-overlay.json"
cd server
export GOWORK=off GOMAXPROCS=4 GOMEMLIMIT=3GiB GOGC=100 DOC_SQL_CASES="$O/sql-final.json"
go test -p 2 -v -overlay="$O/parser-overlay.json" -run '^TestDocumentationSQLParsing$' -count=1 -timeout=60s ./internal/core/parser
go test -p 2 -v -overlay="$O/executor-overlay.json" -run '^TestDocumentationSQLExecution$' -count=1 -timeout=3m ./internal/core/executor
```

## Actual local runtime / clients / tooling

[Runtime smoke](runtime_smoke.py), [log](runtime.log) verifies native server build with trimpath, run.sh without a default YAML, health-check, Quick Start JSON result and SSE frames, transaction rollback, real Go HTTP SDK Query + Batch, raw PGWire Q and pgx extended query, offline CLI backup/restore and re-open with exact SQL rows, encryption CLI status (not initialized), and compilation of check-index. The runtime script is self-contained with the recorded cached tool paths and synthetic test data; run from the checkout using `python3 docs/remediation/measurements/dot-docs/runtime_smoke.py`. SDK probe sources: [Go](go_sdk_smoke.go.txt), [pgx](pgx_smoke.go.txt).

Verified limitations (not successful compatibility): pgx high-level simple mode rejects missing standard_conforming_strings=on; raw constant Q works without bypassing the driver's safety check. Legacy Go TCP and Python handshakes reset. Legacy JS can terminate Node with unhandled ECONNRESET; C++ shell connects at socket level but its first query returns a receive error. The standalone dashboard HTML loads, but /dashboard.js is **404**. The Vite bundle builds but is not mounted. These limitations are now described in user-facing docs.

[Toolchain check](toolchain_check.sh) / [status](toolchain-status.txt): Go HTTP SDK package race tests PASS; JS typecheck/build and [12/12 unit tests](js-tests.log) PASS; [Vite](web-build.log) PASS; Python syntax compile PASS (pytest unavailable, so its mock suite not executed); native C++ build and [26/26 CTest](cpp-ctest.log) PASS using earlier local CMake/GoogleTest cache. Linux amd64 and Windows amd64 Go server cross-builds PASS, runtime untested. Shell syntax of five scripts and make dry-run PASS; native compilation and run.sh already verified above. Full auto-installing build.sh not run.

[Configuration syntax](yaml-syntax.log) verifies 13 YAML files; [JSON/TOML syntax](json-toml-syntax.log) verifies seven manifests. [Compose config](compose-config.log) PASS but [Docker engine](docker-engine.log) unavailable; no image build/run attempted. [Module verification](verify-modules.log) passes server, client/go and sqlfuzz; standalone benchmark module reports missing ziphash for local vaultdb dependency, no clean fetch. This does not invalidate separately measured workspace benchmark results, but standalone dependency verification remains open.

The local tool inventory [tool-availability.log](tool-availability.log) has no psql, external security scanners or actionlint. No network installs. GitHub workflow/YAML syntax and command references reviewed, not actual GitHub job execution. The TLS scan workflow still invokes unconsumed VAULTDB_TLS_CERT/KEY env flags and can ignore scanner failure. The [benchstat gate diagnostic](benchstat-gate.log) on five synthetic samples per case returns 0 for +1%, 1 for +100%, and incorrectly returns 0 for a malformed report with no comparable benchmark rows. These are CI/Q2 acceptance issues, not evidence of green security/performance gates.

## Unified current Go integration

The [eight-step integration](integration/status.txt) completed successfully on fingerprint [473 ec46b16f…](integration/before.txt). The full ordinary Go and race-short suites each passed all 50 packages with tests (two packages have no tests); vet, chaos ×3, legacy compatibility, compatible baseline with race, formatting and git diff check passed. The full Go file manifest and fingerprint matched before and after the run. [Ordinary](integration/ordinary.log), [race](integration/race.log), [chaos](integration/chaos.log), [compatibility](integration/compatibility.log), [baseline reproduction](integration/reproduce.log). This does not execute the explicitly red distributed acceptance tag or prove all 61 cards.

Workspace builds of benchmark and sqlfuzz also passed with offline GOPROXY=off ([log](workspace-tools.log)), despite the separately recorded standalone module verify problem.

The [documentation integrity check](documentation.log) now includes all Markdown under docs and server/docs, including untracked reports and inventory entries; relative references and anchors have no reported errors.

## Remaining R1 / Q1

Documentation text is now reconciled with locally verified behavior, known failures are explicit, and historical evidence remains dated. External deployment (Docker, psql, Linux/Windows runtime), actual browser UI after dashboard fix, legacy SDK compatibility, Python pytest, mTLS and external AI/WASM, real security/CI jobs remain open; the register distinguishes local checks and external blockers. Do not mark the full R1/Q1/Q2 accepted merely because the documentation examples execute. A unified integration report on the current code fingerprint is recorded separately in this directory when complete.
