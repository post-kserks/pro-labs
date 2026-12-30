"""Validate the existing CI job's flat JSON report. Invalid input fails the job."""
import json
from pathlib import Path
import sys


def check(path):
    try:
        findings = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as error:
        print(f"Invalid report: {error}", file=sys.stderr)
        return 2
    if not isinstance(findings, list) or not findings:
        print("Expected a nonempty JSON array of findings", file=sys.stderr)
        return 2
    blocked = 0
    results = 0
    for row in findings:
        if not isinstance(row, dict) or any(
            not isinstance(row.get(key), str) or not row[key].strip()
            for key in ("id", "severity", "finding")
        ):
            print("Incomplete TLS report row", file=sys.stderr)
            return 2
        severity = row["severity"].strip().upper()
        if severity in {"HIGH", "CRITICAL"}:
            blocked += 1
        elif severity in {"OK", "LOW", "MEDIUM"}:
            results += 1
        elif severity != "INFO":
            print("Inconclusive TLS report status", file=sys.stderr)
            return 2
    if blocked:
        print(f"Blocking TLS findings: {blocked}", file=sys.stderr)
        return 1
    if not results:
        print("Report contains no evaluated checks", file=sys.stderr)
        return 2
    print(f"Evaluated {results} non-informational checks")
    return 0


if __name__ == "__main__":
    sys.exit(check(Path(sys.argv[1])))
