# Sequences

VaultDB can supply a value when an AUTO_INCREMENT column is omitted from an INSERT.

## AUTO_INCREMENT

Any `INT` column can be declared with `AUTO_INCREMENT`:

```sql
CREATE TABLE users (
    id INT AUTO_INCREMENT PRIMARY KEY,
    name TEXT
);

INSERT INTO users (name) VALUES ('Alice');  -- id = 1
INSERT INTO users (name) VALUES ('Bob');    -- id = 2
```

## How It Works

1. When a row is inserted without a value for the AUTO_INCREMENT column, VaultDB generates the next value
2. The in-memory counter is keyed by database, table and column name.
3. When no counter is cached, the engine scans current rows to seed it with `max(existing values) + 1`.
4. AUTO_INCREMENT columns should typically be PRIMARY KEY or UNIQUE

## Limitations

- Sequence values are not gaps-free (deletes create gaps)
- AUTO_INCREMENT only works with INT columns
- Applications should not depend on reset on TRUNCATE or gap-free values across rollback or restart.
