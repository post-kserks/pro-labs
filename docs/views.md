# Views

Views are named SQL queries stored in the database schema.

## Creating Views

```sql
CREATE VIEW active_users AS
SELECT id, name, email
FROM users
WHERE status = 'active';
```

## Querying Views

```sql
SELECT * FROM active_users WHERE name LIKE 'A%';
```

## Dropping Views

```sql
DROP VIEW active_users;
```

## Limitations

- Views are not materialized (re-evaluated on each query)
- Views cannot be updated (INSERT/UPDATE/DELETE through views is not supported)
- View definitions reference tables by name. Dependency checks apply to DDL that affects their definitions.
- Views expand into SELECT execution. Verify combinations of nested queries, CTEs and RLS against your schema.
