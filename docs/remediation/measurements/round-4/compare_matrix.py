"""Summarize independent matrix runs. Historical measurements are a screen only."""
import csv
from pathlib import Path
from statistics import median

root = Path(__file__).resolve().parent
key = ('n', 'case', 'clients')
metrics = ('ns_op', 'B_op', 'allocs_op', 'peak_rss_B')
with (root.parents[2] / 'performance/results/metrics.csv').open() as source:
    reader = csv.DictReader(source)
    fields = reader.fieldnames[1:]
    old = {tuple(r[k] for k in key): r for r in reader if r['series'] == 'matrix'}
fingerprint = (root / 'q2/before.txt').read_text()
groups = []
for name in ('q2', 'matrix-2', 'matrix-3'):
    directory = root / name
    for moment in ('before', 'after'):
        assert (directory / (moment+'.txt')).read_text() == fingerprint
    lines = (directory / 'matrix.log').read_text().splitlines()
    assert lines.count('PASS') == 3 and not any('FAIL' in x for x in lines)
    checks = [x for x in lines if x.startswith('CHECK ')]
    assert sorted(checks) == sorted(
        f'CHECK n={n} mode={mode} bound={bound} rows={bound-1}'
        for n in (10000, 100000, 1000000) for mode in ('index', 'scan') for bound in (20, 200))
    rows = {}
    for line in lines:
        if not line.startswith('DATA '):
            continue
        row = dict(zip(fields, line[5:].split(','), strict=True))
        idx = tuple(row[k] for k in key)
        assert idx not in rows
        rows[idx] = row
    if groups:
        assert rows.keys() == groups[0].keys()
    groups.append(rows)
with (root / 'matrix-summary.csv').open('w', newline='') as target:
    out = csv.writer(target, lineterminator='\n')
    out.writerow((*key, 'samples_per_run', 'metric', 'min', 'median', 'max', 'historical', 'delta_pct', 'above_10pct_and_span'))
    for idx, row in groups[0].items():
        assert all(g[idx]['samples'] == row['samples'] for g in groups)
        for metric in metrics:
            numbers = [int(g[idx][metric]) for g in groups]
            lo, mid, hi = min(numbers), median(numbers), max(numbers)
            historical = old.get(idx)
            same = historical and historical['samples'] == row['samples']
            base = int(historical[metric]) if same else None
            delta = round(100*(mid-base)/base, 2) if base else ''
            flag = (mid > 1.10*base and mid-base > hi-lo) if same else ''
            out.writerow((*idx, row['samples'], metric, lo, mid, hi, base, delta, flag))
print(len(groups), 'runs,', len(groups[0]), 'cases per run, 36 exact range checks')
