"""Fingerprint actual non-diagnostic server sources including local, untracked fixes."""
from hashlib import sha256
from pathlib import Path
root = Path(__file__).resolve().parents[2]
files = [root / 'go.work', root / 'go.work.sum', root / 'server/go.mod', root / 'server/go.sum']
files.extend(p for p in (root / 'server').rglob('*.go') if p.name not in {'performance_audit_test.go','performance_export_test.go'})
h = sha256()
for p in sorted(files):
    h.update(str(p.relative_to(root)).encode() + b'\0' + sha256(p.read_bytes()).digest())
print(len(files), h.hexdigest())
