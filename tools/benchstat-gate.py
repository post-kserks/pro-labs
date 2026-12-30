#!/usr/bin/env python3
"""Check the two-sample tables emitted by benchstat -format csv."""

import csv
from decimal import Decimal
from itertools import groupby
import re
import sys


PERCENT = re.compile(r"[+-]?[0-9]+(?:\.[0-9]+)?%")
INTERVAL = re.compile(r"(?:[0-9]+%|∞|\?)")
COMPARISON = re.compile(r"(?:p=(?:0\.[0-9]+|1\.0+) )?n=[1-9][0-9]*(?:\+[1-9][0-9]*)?")
DECIMAL = re.compile(r"[+-]?[0-9]+(?:\.[0-9]*)?(?:[eE][+-]?[0-9]+)?")


def bad_row(row):
    return ValueError(f"malformed benchstat CSV row: {row!r}")


def comparisons(rows):
    # CSV tables are separated by a blank row, optionally followed by
    # configuration labels such as "goos: darwin".
    for has_data, block in groupby(rows, key=lambda row: row not in ([], [""])):
        if not has_data:
            continue
        columns = next(block)
        while len(columns) == 1 and ": " in columns[0]:
            columns = next(block, [])

        headers = next(block, [])
        if columns == ["", "baseline", "", "candidate", "", "", ""]:
            if len(headers) != 7:
                raise bad_row(headers)
            unit = headers[1]
            if not unit or headers != ["", unit, "CI", unit, "CI", "vs base", "P"]:
                raise bad_row(headers)
        elif columns in (["", "baseline", ""], ["", "candidate", ""]):
            if len(headers) != 3 or not headers[1] or headers != ["", headers[1], "CI"]:
                raise bad_row(headers)
            unit = headers[1]
        else:
            raise bad_row(columns)

        for row in block:
            if len(row) not in (3, 5, 7) or len(row) > len(headers) or not row[0].strip():
                raise bad_row(row)
            if row[0] == "geomean":
                continue
            name, old, old_ci, new, new_ci, delta, comparison = row + [""] * (7 - len(row))
            for value, interval in ((old, old_ci), (new, new_ci)):
                if (value or interval) and not (DECIMAL.fullmatch(value) and INTERVAL.fullmatch(interval)):
                    raise bad_row(row)
            if not (old and new):
                # Missing baseline or candidate is valid, but unpaired.
                if not (old or new) or delta or comparison:
                    raise bad_row(row)
                continue
            if not COMPARISON.fullmatch(comparison):
                raise bad_row(row)
            if delta == "~":
                yield name, unit, None
            elif PERCENT.fullmatch(delta):
                yield name, unit, Decimal(delta[:-1])
            elif delta == "?" and Decimal(old) == 0:
                raise ValueError(f"{name} ({unit}): undefined delta from zero baseline")
            else:
                raise bad_row(row)


def main(threshold, report, diagnostics):
    try:
        if not re.fullmatch(r"[0-9]+(?:\.[0-9]+)?", threshold):
            raise ValueError("threshold must be a non-negative number")
        with open(diagnostics, encoding="utf-8") as warnings:
            # benchstat prints statistical footnotes as spreadsheet cell
            # references. Input syntax errors also go to stderr, but with
            # file:line: prefixes and a successful benchstat exit code.
            if any(line.strip() and not re.match(r"[A-Z]+[0-9]+: ", line) for line in warnings):
                raise ValueError("benchstat warnings contain input or tool errors")
        with open(report, encoding="utf-8", newline="") as output:
            rows = list(comparisons(csv.reader(output, strict=True)))
        if not rows:
            raise ValueError("no comparable benchmark rows")
    except (ValueError, csv.Error, OSError) as exc:
        print(f"ERROR: {exc}", file=sys.stderr)
        return 2

    regressions = [(name, unit, delta) for name, unit, delta in rows
                   if delta is not None and delta > Decimal(threshold)]
    for name, unit, delta in regressions:
        print(f"REGRESSION: {name} ({unit}) increased by {delta}% (threshold: {threshold}%)")
    if regressions:
        print(f"FAIL: Benchmark regression detected exceeding {threshold}%")
        return 1
    print(f"PASS: No regressions exceeding {threshold}% in {len(rows)} comparable benchmark rows")
    return 0


if __name__ == "__main__":
    sys.exit(main(*sys.argv[1:]))
