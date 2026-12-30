"""Offline gate test. No network, containers or scanners."""
from pathlib import Path
import json
import subprocess
import sys
import tempfile

root = Path(__file__).resolve().parents[5]
workflow = root / ".github/workflows/testssl.yml"
checker = root / "tools/security/check_tls_report.py"
steps = json.loads(subprocess.check_output([
    "ruby", "-ryaml", "-rjson", "-e",
    'puts JSON.generate(YAML.load_file(ARGV[0]).fetch("jobs").fetch("testssl").fetch("steps"))',
    str(workflow),
]))
scripts = {s["name"]: s["run"] for s in steps if "run" in s}
for name, script in scripts.items():
    subprocess.run(["bash", "-n"], input=script, text=True, check=True)
    print("syntax OK", name)
assert "|| true" not in scripts["Run testssl.sh"]
start = scripts["Start server with TLS"]
assert all(x in start for x in ("--tls-cert", "--tls-key", "--cacert", "127.0.0.1:15433:5433", "exit 1"))
assert "VAULTDB_TLS" not in start and "docker exec" not in start
with tempfile.TemporaryDirectory() as tmp:
    report = Path(tmp) / "report.json"
    def finding(level):
        return {"id": "test", "severity": level, "finding": "fixture"}
    cases = [
        ("missing", None, 2), ("malformed", "{", 2), ("empty", "[]", 2),
        ("shape", "{}", 2), ("incomplete", '[{"severity":"OK"}]', 2),
        ("unknown", [finding("UNKNOWN")], 2), ("error", [finding("ERROR")], 2),
        ("only metadata", [finding("INFO")], 2),
        ("high", [finding("OK"), finding("HIGH")], 1),
        ("critical", [finding("critical")], 1),
        ("evaluated", [finding(level) for level in ("INFO", "OK", "LOW", "MEDIUM")], 0),
    ]
    for name, value, want in cases:
        if value is not None:
            report.write_text(value if isinstance(value, str) else json.dumps(value))
        result = subprocess.run([sys.executable, str(checker), str(report)], capture_output=True)
        print(name, "expected", want, "actual", result.returncode)
        if result.returncode != want:
            raise SystemExit(1)
