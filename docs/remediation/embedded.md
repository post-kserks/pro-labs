# Embedded Go API

Use one call to `db.Query` for a single statement. For several statements in one transaction, keep the handle returned by `Begin`. The old sequence of separate `db.Query` calls with BEGIN and ROLLBACK did not share a session. Transaction control on the one-shot API now returns `vaultdb.ErrTxControl`.

```go
func adjust(db *vaultdb.VaultDB) error {
    tx, err := db.Begin("demo")
    if err != nil {
        return err
    }
    defer tx.Rollback()
    if _, err := tx.Query("UPDATE items SET qty = qty + 1 WHERE id = 1"); err != nil {
        return err
    }
    return tx.Commit()
}
```

A handle owns a single session. QueryContext cancellation applies to that call. Check every returned error and roll back on failure. Commit consumes the handle even if it returns an error. Check `errors.Is(err, vaultdb.ErrCommitUnknown)` after either `db.Query` or `tx.Commit`. If it matches, close and reopen the database, then look up the operation by its application key before deciding whether to retry. The write may already have committed. Calls on a completed handle return ErrTxDone. Close waits for in-flight calls and rolls back abandoned handles. Calls on a closed database return ErrClosed.
