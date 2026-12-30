#!/bin/bash
# Non-destructive checks; use only cached tools and temporary build outputs.
set -u
root=$(cd "$(dirname "$0")/../../../.." && pwd)
cd "$root"
out="$root/docs/remediation/measurements/dot-docs"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GOMAXPROCS=4 GOWORK=off GOMEMLIMIT=3GiB GOGC=100
export GOCACHE="${GOCACHE:-/tmp/vaultdb-doc-gocache}"
record() {
 name=$1;shift
 "$@" > "$out/$name.log" 2>&1
 code=$?
 printf '%s exit=%s\n' "$name" "$code"
}
record shell-syntax bash -c 'for f in "$@"; do bash -n "$f" || exit; done' _ build.sh run.sh tools/benchstat-gate.sh tools/security/generate-sbom.sh tools/security/tls_scan.sh
record make-dry-run make -n build
record docker-engine docker info --format '{{.ServerVersion}}'
record compose-config env VAULTDB_AUTH_SECRET=doc-only-secret VAULTDB_API_TOKENS=doc-only-token docker compose --env-file /dev/null config --quiet
record go-sdk-test bash -c 'cd "$1/client/go" && go test -p 2 -race -count=1 -timeout=90s ./...' _ "$root"
mkdir -p "$tmp/js" "$tmp/web" "$tmp/py"
cp -R client/js/src client/js/tests client/js/package.json client/js/package-lock.json client/js/tsconfig.json "$tmp/js/"
ln -s "$root/client/js/node_modules" "$tmp/js/node_modules"
record js-typecheck bash -c 'cd "$1" && ./node_modules/.bin/tsc --noEmit' _ "$tmp/js"
record js-build bash -c 'cd "$1" && ./node_modules/.bin/tsc' _ "$tmp/js"
tsx=$(find "$HOME/.npm/_npx" -path '*/node_modules/.bin/tsx' -print 2>/dev/null | head -1)
if [ -n "$tsx" ]; then
 record js-tests bash -c 'cd "$1" && "$2" --test tests/client.test.ts' _ "$tmp/js" "$tsx"
else printf 'offline tsx cache missing\n' > "$out/js-tests.log";printf 'js-tests blocked\n';fi
# Copy only source and package/config files, no generated artifacts or local deps.
web="$root/server/internal/httpserver/web"
(cd "$web" && tar -cf - --exclude=node_modules --exclude=dist --exclude=.git .) | (cd "$tmp/web" && tar -xf -)
ln -s "$web/node_modules" "$tmp/web/node_modules"
record web-build bash -c 'cd "$1" && npm run build' _ "$tmp/web"
cp -R client/python/vaultdb client/python/tests client/python/setup.py "$tmp/py/"
record python-compile python3 -m compileall -q "$tmp/py"
record python-tests bash -c 'cd "$1" && python3 -m pytest -q' _ "$tmp/py"
ctesttools="/private/tmp/vdb-ctest.wrVagY61/tools/cmake/data/bin"
ctestbuild="/private/tmp/vdb-ctest.wrVagY61/verify/release"
if [ -x "$ctesttools/cmake" ] && [ -f "$ctestbuild/CMakeCache.txt" ];then
 record cpp-build "$ctesttools/cmake" --build "$ctestbuild" --parallel 2
 record cpp-ctest "$ctesttools/ctest" --test-dir "$ctestbuild" --no-tests=error --output-on-failure
else printf 'cached CMake test build unavailable\n' > "$out/cpp-ctest.log";printf 'cpp-ctest blocked\n';fi
{
 printf 'tool availability:\n'
 for item in psql actionlint gitleaks golangci-lint trivy semgrep testssl cyclonedx-gomod;do
   command -v "$item" || printf '%s: unavailable\n' "$item"
 done
} > "$out/tool-availability.log"
cat "$out/tool-availability.log"
# Cross-build only, no claim of runtime or platform-specific test execution.
record linux-build bash -c 'cd "$1/server" && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -p 2 -o "$2/vaultdb-linux" ./cmd/vaultdb-server' _ "$root" "$tmp"
record windows-build bash -c 'cd "$1/server" && GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -p 2 -o "$2/vaultdb-windows.exe" ./cmd/vaultdb-server' _ "$root" "$tmp"
