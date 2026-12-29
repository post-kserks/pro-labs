"""Rebuild reports from the sequential runs, without starting VaultDB."""
import csv
from pathlib import Path
import sys

root = Path(sys.argv[1]) if len(sys.argv)>1 else Path(__file__).parent/'results'
fields = ('n case samples clients ns_op B_op allocs_op ops_s p50_ns p95_ns p99_ns cpu_ns_op '
          'gcs gc_pause_ns heap_before_B heap_after_B peak_rss_B wal_writes wal_bytes wal_syncs '
          'wal_sync_ns wal_truncates files_delta_B pages_before pages_after dirty_after').split()
rows = []
sections = ['# Результаты замеров SQL и контрольных вызовов',
            'Все времена в таблицах даны в микросекундах. Среднее равно длительности серии на одну операцию. '
            'Квантили отражают длительности отдельных вызовов. Для серий короче 20 и 100 вызовов скрыты p95 и p99 соответственно. '
            'В столбцах GC и Sync указаны суммы по серии. В [CSV](metrics.csv) исходные времена в нс и дополнительные счётчики. '
            'Единица работы tx10 и bulk100 — весь пакет. У mixed общие квантили, разбивка есть в журнале.']
for section, folder, sizes in [('matrix','',[10000,100000,1000000]),('contrasts','extra',[10000,100000]),('mixed','mixed',[100000])]:
    path = root/(section+'.log')
    if not path.exists():
        path = root/folder/path.name
    lines = path.read_text().splitlines()
    if lines.count('PASS')!=len(sizes) or any('FAIL' in x for x in lines):
        raise ValueError(f'Incomplete {path}')
    data = [x[5:].split(',') for x in lines if x.startswith('DATA ')]
    if {int(x[0]) for x in data} != set(sizes) or any(len(x)!=len(fields) for x in data):
        raise ValueError(f'Incorrect data in {path}')
    for n in sizes:
        seen = set()
        sections += [f'## {section} · {n:,}'.replace(',', ' '),
                     '| Сценарий | Клиенты | Вызовы | мкс/оп | p50 | p95 | p99 | оп/с | Б/оп | Алл./оп | GC | Sync |\n'
                     '|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|']
        for values in data:
            if int(values[0]) != n:
                continue
            d = dict(zip(fields,values))
            key = d['case'],d['clients']
            if key in seen or int(d['samples'])<1:
                raise ValueError(key)
            seen.add(key)
            rows.append([section]+values)
            def us(field, min_samples=1):
                return f'{int(d[field])/1000:.3f}' if int(d['samples'])>=min_samples else '—'
            cells = [d['case'], d['clients'], d['samples'], us('ns_op'), us('p50_ns'), us('p95_ns',20),
                     us('p99_ns',100), d['ops_s'], d['B_op'], d['allocs_op'], d['gcs'], d['wal_syncs']]
            sections[-1] += '\n| ' + ' | '.join(cells) + ' |'
with (root/'metrics.csv').open('w',newline='') as f:
    writer = csv.writer(f,lineterminator='\n')
    writer.writerow(['series']+fields)
    writer.writerows(rows)
(root/'MEASUREMENTS.md').write_text('\n\n'.join(sections)+'\n')
print(f'{len(rows)} rows')
