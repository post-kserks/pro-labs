# User-Defined Functions and Procedures

VaultDB supports creating custom functions and procedures with SQL bodies and WebAssembly modules.

## SQL User-Defined Functions

Functions return a single value and can be used in expressions.

### Creating a SQL Function

```sql
CREATE FUNCTION constant_two() RETURNS INT AS 'SELECT 2' LANGUAGE SQL;
```

### Using a Function

```sql
SELECT constant_two();  -- Returns 2
```

### Dropping a Function

```sql
DROP FUNCTION constant_two;
```

## WASM User-Defined Functions

Create custom SQL functions backed by WebAssembly modules for performance-critical operations.

### Creating a WASM Function

```sql
CREATE FUNCTION hash_pii(value TEXT) RETURNS TEXT
LANGUAGE WASM
AS 'plugins/hash_pii.wasm'
WITH (memory_limit = '16MB', timeout = '100ms');
```

### WASM Options

| Option | Description | Example |
|--------|-------------|---------|
| `memory_limit` | Maximum memory (KB, MB, GB) | `'16MB'`, `'512KB'`, `'1GB'` |
| `timeout` | Maximum execution time (Go duration format) | `'100ms'`, `'5s'`, `'1m'` |

### Using a WASM Function

```sql
-- Call it like any SQL function
SELECT hash_pii(email) FROM users;
```

### WASM Function Requirements

- WASM modules must export a `main` function
- Functions accept and return string values
- Memory is isolated per execution
- Timeouts prevent infinite loops

## PL/pgSQL Stored Functions

VaultDB includes a built-in PL/pgSQL interpreter (`ExecutePLPGSQL`) that supports multi-statement procedural logic inside stored functions created with `LANGUAGE plpgsql`.

### Variable Declarations and Assignments

Functions can declare local variables inside a `DECLARE` section (e.g., `NUMERIC`, `INT`, `TEXT`, `BOOL`, `TIMESTAMPTZ`) and assign values using `:=` within `BEGIN ... END` blocks:

```sql
CREATE FUNCTION calculate_total(price FLOAT, quantity INT) RETURNS FLOAT AS $$
DECLARE
    subtotal FLOAT;
    tax_rate FLOAT;
    total FLOAT;
BEGIN
    subtotal := price * quantity;
    tax_rate := 0.15;
    total := subtotal + (subtotal * tax_rate);
    RETURN total;
END;
$$ LANGUAGE plpgsql;
```

### Scalar and Tabular Returns

PL/pgSQL functions support both scalar returns (`RETURN expr`) and query results (`RETURNS SETOF TEXT` with `RETURN QUERY SELECT ...`):

```sql
CREATE FUNCTION get_active_users(min_score INT) RETURNS SETOF TEXT AS $$
BEGIN
    RETURN QUERY SELECT name FROM users WHERE score >= min_score AND status = 'active';
END;
$$ LANGUAGE plpgsql;
```

### DDL Validation Behavior

When defining stored functions via `CREATE FUNCTION`, DDL validation behavior varies across function languages:
- **`LANGUAGE SQL` and `LANGUAGE WASM`**: Validated immediately during `CREATE FUNCTION`. For `LANGUAGE SQL`, the body is parsed right during creation to ensure it is a valid `SELECT` or `CTE` statement without subquery DML. For `LANGUAGE WASM`, the module path and execution options (`memory_limit`, `timeout`) are verified at creation time.
- **`LANGUAGE plpgsql`**: The function body is not parsed or executed during `CREATE FUNCTION`. Instead, the raw PL/pgSQL body string is stored directly in the `_objects` catalog. When the function is called at runtime, the body is fetched and evaluated dynamically by the `ExecutePLPGSQL` interpreter.

## Procedures

Procedures execute SQL statements sequentially. The current CALL implementation does not bind declared parameters into the body; use parameterless procedures and do not assume all statements are atomic as a unit.

### Creating a Procedure

```sql
CREATE PROCEDURE update_status() AS $$
    UPDATE users SET status = 'active' WHERE id = 1;
    INSERT INTO audit_log (user_id, action) VALUES (1, 'status_update');
$$ LANGUAGE SQL;
```

### Calling a Procedure

```sql
CALL update_status();
```

### Dropping a Procedure

```sql
DROP PROCEDURE update_status;
```

## Parameter Binding

SQL scalar functions substitute named parameters in WHERE expressions; positional parameters in their projection are not supported. PL/pgSQL functions support named arguments in expressions. Procedure arguments are not bound by the current CALL evaluator:

```sql
CREATE FUNCTION get_user_name(user_id INT) RETURNS TEXT AS 'SELECT name FROM users WHERE id = user_id' LANGUAGE SQL;
```

## Limitations

- SQL scalar functions return a single value. PL/pgSQL `RETURN QUERY` with a `SETOF` declaration is a limited result path; `RETURNS TABLE(...)` and table functions in FROM are unsupported.
- Procedures execute multi-statement blocks
- SQL function bodies must be SELECT statements
- SQL UDF argument substitution is limited to WHERE; PL/pgSQL named arguments have separate evaluation. Procedure argument binding is not implemented.
- Use trusted WASM modules and treat memory, cancellation and path guards as acceptance criteria. The server does not expose a SQL host API to WASM functions.
