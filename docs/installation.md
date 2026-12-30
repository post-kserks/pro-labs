# Installation

## Build the server

Use Go 1.26 or newer. From the repository root:

```bash
mkdir -p build
(cd server && go build -trimpath -o ../build/vaultdb-server ./cmd/vaultdb-server)
```

The server and Go workspace declare Go 1.26.0. Use the checkout for builds because the server's module name is `vaultdb`. `build.sh` is a broader build script that can install dependencies and build the C++ clients, frontend, benchmark tool and container. See [Contributing](../CONTRIBUTING.md) for its prerequisites.

## Verify the executable

Start a local instance with a fresh temporary data directory:

```bash
VAULTDB_AUTH_ENABLED=false ./build/vaultdb-server -host 127.0.0.1 -data "$(mktemp -d)"
```

From another terminal:

```bash
./build/vaultdb-server -health-check -monitor-port 5433
curl -fsS http://127.0.0.1:5433/ready
```

The optional `./run.sh` convenience wrapper uses a built server and the local `./vaultdb.yaml` if it exists. If absent, it uses defaults; an explicit invalid config is rejected. Run it only from an intended checkout/data directory. The three default listeners are PGWire on 5432, the HTTP API on 8080, and the monitor on 5433. See [Quick Start](quickstart.md) for SQL requests, [Configuration](configuration.md) for authentication and flags, and [Deployment](deployment.md) for Docker Compose.

## Optional tools

Build the backup CLI from the same checkout:

```bash
(cd server && go build -trimpath -o ../build/vaultdb-backup ./cmd/vaultdb-backup)
```

See [Backup and Restore](backup.md) before using that tool on a data directory. [Clients](client.md) describes the optional C++ build and client compatibility.
