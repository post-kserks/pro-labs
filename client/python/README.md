# VaultDB Python Client

Python SDK for the legacy NDJSON protocol. The VaultDB 2.1 server on port 5432 speaks PostgreSQL wire protocol. Use these examples with a compatible legacy test server. A real connection to the current PGWire listener received a connection reset. See [current client options](../../docs/client.md).

## Install

```bash
cd client/python
pip install -e .
```

## Usage

```python
from vaultdb import Client

# Basic query
with Client("localhost", 5432, "vdb_sk_your_token") as db:
    resp = db.query("SELECT * FROM users WHERE id = $1;", params=[42])
    print(resp["rows"])

# With explicit database
with Client("localhost", 5432, "vdb_sk_your_token") as db:
    resp = db.query("SELECT 1;", database="mydb")
    print(resp)

# Transactions
with Client("localhost", 5432, "vdb_sk_your_token") as db:
    db.begin()
    db.query("INSERT INTO users (name) VALUES ($1);", params=["bob"])
    db.commit()
```

## Manual connection

```python
db = Client("localhost", 5432, "vdb_sk_your_token")
info = db.connect()
print(info["server_version"])

resp = db.query("SELECT 1;")
db.close()
```

## Tests

```bash
pip install pytest
cd client/python
python -m pytest tests/ -v
```
