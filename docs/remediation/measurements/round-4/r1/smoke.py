import contextlib
import json
import os
from pathlib import Path
import socket
import ssl
import subprocess
import tempfile
import time
import urllib.error
import urllib.request

binary = os.environ["VAULTDB_R1_BINARY"]
def request(base, path, body=None, token=None, context=None):
    data = None if body is None else json.dumps(body).encode()
    headers = {} if body is None else {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    req = urllib.request.Request(base + path, data=data, headers=headers)
    try:
        with urllib.request.urlopen(req, timeout=1, context=context) as result:
            return result.status, result.headers, result.read().decode()
    except urllib.error.HTTPError as err:
        return err.code, err.headers, err.read().decode()

@contextlib.contextmanager
def run(path, authenticated=False, cert=None, tls_yaml=False):
    with contextlib.ExitStack() as stack:
        sockets = [stack.enter_context(socket.socket()) for _ in range(3)]
        for sock in sockets:
            sock.bind(("127.0.0.1", 0))
        port, api, monitor = [sock.getsockname()[1] for sock in sockets]
    config = path / "vaultdb.yaml"
    args = [binary, "-host", "127.0.0.1", "-port", str(port),
            "-http-port", str(api), "-monitor-port", str(monitor),
            "-data", str(path / "data"), "-config", str(config)]
    if not tls_yaml and cert is not None:
        args += ["-tls-cert", str(cert), "-tls-key", str(cert.with_name("key.pem"))]
    config_text = "auth:\n  localhost_bypass: false\n"
    if tls_yaml:
        config_text += f"server:\n  tls:\n    enabled: true\n    enforce: true\n    min_version: '1.3'\n    cert_file: {cert}\n    key_file: {cert.with_name('key.pem')}\n"
    config.write_text(config_text)
    env = dict(os.environ, VAULTDB_AUTH_ENABLED=str(authenticated).lower(),
        VAULTDB_AUTH_SECRET="isolated-r1-secret", VAULTDB_API_TOKENS="r1-test-token")
    scheme = "https" if cert and not tls_yaml else "http"
    ssl_context = ssl.create_default_context(cafile=str(cert)) if scheme == "https" else None
    with (path / "server.log").open("w") as log:
        proc = subprocess.Popen(args, stdout=log, stderr=subprocess.STDOUT, env=env)
        monitor_url = f"{scheme}://127.0.0.1:{monitor}"
        try:
            for attempt in range(100):
                if proc.poll() is not None:
                    raise RuntimeError(f"server exited: {proc.returncode}")
                try:
                    code, _, _ = request(monitor_url, "/ready", context=ssl_context)
                    if code == 200:
                        break
                except (urllib.error.URLError, OSError):
                    pass
                time.sleep(.025)
            else:
                raise RuntimeError("no response from local server")
            yield f"{scheme}://127.0.0.1:{api}", monitor_url, monitor, ssl_context
        finally:
            proc.terminate()
            assert proc.wait(timeout=15) == 0
            log.flush()
            text=(path / "server.log").read_text()
            assert "shutdown complete" in text and "final checkpoint failed" not in text, text

with tempfile.TemporaryDirectory(prefix="vaultdb-r1-smoke-") as raw:
    root = Path(raw)
    with run(root) as (api, monitor, monitor_port, ctx):
        for db, query in [
            ("", "CREATE DATABASE demo;"),
            ("demo", "CREATE TABLE users (id INT PRIMARY KEY, name TEXT NOT NULL, age INT);"),
            ("demo", "INSERT INTO users VALUES (1, 'Alice', 30), (2, 'Bob', 25);"),
            ("demo", "CREATE INDEX idx_users_age ON users (age);"),
            ("demo", "CREATE TABLE changes (user_id INT);"),
            ("demo", "CREATE TRIGGER mark_insert AFTER INSERT ON users BEGIN INSERT INTO changes (user_id) VALUES (1); END;"),
            ("demo", "INSERT INTO users VALUES (3, 'Carla', 15);"),
            ("demo", "DELETE FROM users WHERE id = 3;"),
            ("demo", "DROP TRIGGER mark_insert;")
        ]:
            code, _, payload = request(api, "/api/query", {"database": db, "query": query})
            assert code == 200 and json.loads(payload)["status"] == "ok", (code, payload)
        code, _, body = request(api, "/api/query", {"database":"demo", "query":"SELECT id, name, age FROM users WHERE age > $1 ORDER BY id;", "params":["20"]})
        assert code == 200 and json.loads(body)["rows"] == [[1, "Alice", 30], [2, "Bob", 25]], body
        code, _, body = request(api, "/api/query", {"database":"demo", "query":"SELECT user_id FROM changes;"})
        assert code == 200 and json.loads(body)["rows"] == [[1]], body
        code, headers, body = request(api, "/api/query/stream", {"database":"demo", "query":"SELECT name FROM users ORDER BY id;"})
        assert code == 200 and headers.get_content_type() == "text/event-stream"
        assert body == 'event: columns\ndata: ["name"]\n\nevent: row\ndata: ["Alice"]\n\nevent: row\ndata: ["Bob"]\n\nevent: done\ndata: {}\n\n', body
        code, _, body = request(api, "/api/query", {"database":"demo", "query":"BEGIN;"})
        session_id = json.loads(body)["session_id"]
        code, _, body = request(api, "/api/query", {"database":"demo", "query":"UPDATE users SET age = 31 WHERE id = 1;", "session_id":session_id})
        assert code == 200 and "Buffered UPDATE" in json.loads(body)["message"], body
        code, _, body = request(api, "/api/query", {"database":"demo", "query":"ROLLBACK;", "session_id":session_id})
        assert code == 200 and json.loads(body)["status"] == "ok", body
        code, _, body = request(api, "/api/query", {"database":"demo", "query":"SELECT age FROM users WHERE id = 1;"})
        assert code == 200 and json.loads(body)["rows"] == [[30]], body
        assert request(api, "/")[0] == 404
        code, _, health = request(monitor, "/health")
        assert code == 200 and json.loads(health)["status"] == "ok", health
        print("PASS native HTTP CLI, DDL, DML, index, JSON parameters, SSE framing, transaction rollback, monitor health and frontend root status")
        result = subprocess.run([binary, "-health-check", "-monitor-port", str(monitor_port)], capture_output=True, text=True)
        assert result.returncode == 0, result.stderr
        print("PASS native CLI health-check on HTTP")
        code, _, body = request(api, "/api/query/stream", {"database":"demo", "query":"BEGIN"})
        assert code==200 and body.startswith("event: done\ndata: "), body
        lease=json.loads(body.split("data: ",1)[1])["session_id"]
        code, _, body = request(api, "/api/query", {"database":"demo", "query":"INSERT INTO users VALUES (4, 'Dave', 60)", "session_id":lease})
        assert code==200 and json.loads(body)["affected"]==1, body
        # SIGTERM while the transaction is idle. No COMMIT was sent.
    for i in range(2):
        with run(root) as (api, monitor, monitor_port, ctx):
            code, _, body = request(api, "/api/query", {"database":"demo","query":"SELECT id FROM users ORDER BY id"})
            assert code==200 and json.loads(body)["rows"]==[[1],[2]], body
            print("PASS SSE BEGIN, JSON INSERT without COMMIT, SIGTERM and reopen",i+1)
    cert = root / "cert.pem"
    subprocess.run(["openssl", "req", "-x509", "-nodes", "-newkey", "rsa:2048",
        "-keyout", str(root / "key.pem"), "-out", str(cert), "-days", "1",
        "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1"],
        check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    path = root / "yaml"
    path.mkdir()
    with run(path, authenticated=True, cert=cert, tls_yaml=True) as (api, monitor, monitor_port, ctx):
        assert request(api, "/api/query", {"query":"SELECT 1;"})[0] == 401
        code, _, body = request(api, "/api/query", {"query":"SELECT 1;"}, token="r1-test-token")
        assert code == 200 and json.loads(body)["rows"] == [["1"]], (code, body)
        assert request(monitor, "/metrics")[0] == 401
        assert request(monitor, "/metrics", token="r1-test-token")[0] == 200
        print("PASS negative authentication, raw startup bearer token, auth-gated monitor metrics; confirmed TLS YAML left HTTP active")
    path = root / "cli"
    path.mkdir()
    with run(path, authenticated=True, cert=cert) as (api, monitor, monitor_port, ctx):
        code, _, body = request(api, "/api/query", {"query":"SELECT 1;"}, token="r1-test-token", context=ctx)
        assert code == 200 and json.loads(body)["rows"] == [["1"]], (code, body)
        result = subprocess.run([binary, "-health-check", "-monitor-port", str(monitor_port)], capture_output=True, text=True)
        print(f"PASS CLI certificate verified by HTTPS client; built-in health-check exit={result.returncode} stderr={result.stderr.rstrip()!r}")
