"""Build the audited engine in a temporary directory, then reopen its data twice."""
from pathlib import Path
import os
import subprocess
import tempfile
import zipfile


BASE = "133afab5b646105225ec6d499e4b808154ed334f"
SERVER = Path(__file__).resolve().parents[3] / "server"
ENV = dict(os.environ, GOWORK="off")
PROBE = r'''package main

import (
    "fmt"
    "os"

    "vaultdb"
)

func check(err error) {
    if err != nil {
        panic(err)
    }
}

func main() {
    mode, dir := os.Args[1], os.Args[2]
    db, err := vaultdb.Open(dir)
    check(err)
    if mode == "read" {
        result, err := db.Query("legacy", "SELECT id,qty FROM items ORDER BY id")
        check(err)
        if fmt.Sprint(result.Rows) != "[[1 10] [2 20]]" {
            panic(fmt.Sprintf("unexpected legacy rows %v", result.Rows))
        }
        check(db.Close())
        return
    }

    _, err = db.Query("", "CREATE DATABASE legacy")
    check(err)
    for _, sql := range []string{
        "CREATE TABLE items (id INT PRIMARY KEY, qty INT)",
        "INSERT INTO items VALUES (1,10)",
        "INSERT INTO items VALUES (2,20)",
    } {
        _, err = db.Query("legacy", sql)
        check(err)
    }
    if mode == "clean" {
        check(db.Close())
    }
    // Returning without Close in the second case leaves WAL recovery to the reader.
}
'''


def run(*args, cwd=SERVER):
    subprocess.run(args, cwd=cwd, env=ENV, check=True, timeout=180)


def main():
    with tempfile.TemporaryDirectory(prefix="vaultdb-compat-") as tmp:
        root = Path(tmp)
        archive = root / "server.zip"
        run("git", "archive", "--format=zip", "-o", archive, BASE + ":server", cwd=SERVER.parent)
        with zipfile.ZipFile(archive) as source:
            source.extractall(root / "old")
        probe = root / "probe.go"
        probe.write_text(PROBE)
        writer, reader = root / "writer", root / "reader"
        run("go", "build", "-o", writer, probe, cwd=root / "old")
        run("go", "build", "-o", reader, probe)
        for mode in ("clean", "without-close"):
            data = root / mode
            run(writer, mode, data)
            for _ in range(2):
                run(reader, "read", data)
            print(f"{mode}: both reopens passed")


if __name__ == "__main__":
    main()
