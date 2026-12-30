# Triggers

The executor fires `AFTER` triggers for INSERT, UPDATE and DELETE on SQL paths that call the trigger hook. The parser accepts `BEFORE` for compatibility, but the executor only runs `AFTER` triggers.

```sql
CREATE TABLE users (id INT PRIMARY KEY);
CREATE TABLE changes (user_id INT);
CREATE TRIGGER mark_insert AFTER INSERT ON users
BEGIN
    INSERT INTO changes (user_id) VALUES (1);
END;
DROP TRIGGER mark_insert;
```

The trigger hook parses and executes a single SELECT, INSERT, UPDATE or DELETE body under the outer write context. It does not populate OLD or NEW row variables. Nested trigger invocation stops once the depth reaches three. Trigger bodies that fail can cause the outer write to fail.

See [trigger parsing](../server/internal/core/parser/parse_ddl_trigger.go), [trigger execution](../server/internal/core/executor/commands.go) and [repository tests](../server/internal/core/executor/feature_tests_test.go).
