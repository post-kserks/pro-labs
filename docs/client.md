# Clients

| Interface | Current route | Evidence |
| --- | --- | --- |
| Embedded Go | `vaultdb.Open`, `Query` and `Begin` | [Embedded transaction lifecycle](../server/tx_test.go) |
| Go HTTP SDK | JSON requests to port 8080 | [Client source](../client/go/client.go), [client tests](../client/go/client_test.go) |
| PGWire | Raw Simple Query / pgx extended queries on port 5432; pgx high-level simple-mode limitation | [pgx integration tests](../server/internal/protocol/pgwire/integration_test.go) |
| Python, JavaScript, C++ and Go TCP SDKs | Legacy NDJSON | [Wire Protocol](tcp-protocol.md) |

## Embedded Go

The server module is named `vaultdb`. Use the source checkout or your workspace's module setup to import it. [Transactions](transactions.md) and the [embedded API migration guide](remediation/embedded.md) cover session lifetime, errors and transaction control.

## Go HTTP SDK

The [Go client module](../client/go/go.mod) is `github.com/xserx/pro-labs/client/go`. This client exposes JSON Query and Batch methods. For SQL transaction session IDs and SSE, use the [HTTP API](api-reference.md) directly.

```go
package main

import (
    "fmt"
    "log"
    vaultdb "github.com/xserx/pro-labs/client/go"
)

func main() {
    client := vaultdb.NewClient("http://127.0.0.1:8080", "")
    result, err := client.Query("demo", "SELECT id, name FROM users WHERE id = $1", "1")
    if err != nil {
        log.Fatal(err)
    }
    if result.Status != "ok" {
        log.Fatal(result.Message)
    }
    fmt.Println(result.Rows)
}
```

Save this as an example Go file outside the SDK source tree and run it using `cd client/go && GOWORK=off go run /absolute/path/to/example.go`. The client module is separate from the root workspace. The example uses the database and loopback server from [Quick Start](quickstart.md). For an authenticated server, pass its token as the second argument to `NewClient`.

## Legacy TCP clients

The [Python](../client/python/README.md) and [JavaScript](../client/js/README.md) READMEs describe SDKs for a legacy NDJSON server. The C++ shell and TUI and the Go TCP client also use that wire format. Their own build and mock-based tests do not establish compatibility with the current PGWire listener. In a real local test the Python and Go TCP handshakes received connection resets; JavaScript exited on an unhandled ECONNRESET; the C++ shell reported a socket connection but failed its first query. The legacy `server/cmd/check-index` also sends NDJSON to port 5432 and should not be used against the current server. Use HTTP or PGWire extended mode instead.

Build the C++ targets with CMake 3.20 or newer, a C++17 compiler and OpenSSL:

```bash
cmake -S client -B client/build -DBUILD_TESTING=ON -DCMAKE_BUILD_TYPE=Release
cmake --build client/build
ctest --test-dir client/build --no-tests=error --output-on-failure
```

C++ targets are `vaultdb`, `vaultdb-shell` and `vaultdb-tui`. CMake requires GoogleTest to build and register the test executable. The C++ client entry points and command-line flags live in [connection.hpp](../client/lib/include/vaultdb/connection.hpp), [shell/main.cpp](../client/shell/main.cpp) and [tui/main.cpp](../client/tui/main.cpp).
