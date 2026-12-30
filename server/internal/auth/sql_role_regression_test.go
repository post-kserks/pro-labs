package auth

import "testing"

func TestSQLRoleCanonicalPermissions(t *testing.T) {
	m, err := New(true, nil, nil, 60, 10, 300)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	w := m.GenerateToken("writer", "writer")
	r := m.GenerateToken("reader", "reader")
	for _, op := range []string{"CREATE_TABLE", "DROP_TABLE", "ALTER_TABLE", "CREATE_INDEX", "DROP_INDEX"} {
		if !m.CheckPermission(w, op) {
			t.Errorf("writer denied declared permission %s", op)
		}
		if m.CheckPermission(r, op) {
			t.Errorf("reader allowed %s", op)
		}
	}
	for _, op := range []string{"BEGIN", "COMMIT", "ROLLBACK", "SAVEPOINT", "ROLLBACK_TO_SAVEPOINT", "RELEASE_SAVEPOINT"} {
		for _, tok := range []string{w, r} {
			if !m.CheckPermission(tok, op) {
				t.Errorf("role %s denied transaction control %s", m.GetTokenRole(tok), op)
			}
		}
	}
	for _, op := range []string{"CREATE_DATABASE", "DROP_DATABASE", "CREATE_ROLE", "GRANT", "REVOKE_TOKEN", "CREATE_TRIGGER", "CREATE_VIEW", "COPY", "EXECUTE", "SET_VARIABLE", "CREATE_TABLE_EXTRA"} {
		for _, tok := range []string{w, r} {
			if m.CheckPermission(tok, op) {
				t.Errorf("role %s unexpectedly allowed %s", m.GetTokenRole(tok), op)
			}
		}
	}
	c := m.GenerateToken("custom", "custom")
	m.SetGrantsProvider(&mockGrantsProvider{grants: map[string]map[string][]string{
		"custom": {"*": {"CREATE TABLE"}, "table_1": {"ALL"}},
		"":       {"*": {"ALL"}},
	}})
	if !m.CheckPermission(c, "CREATE_TABLE") {
		t.Error("explicit global grant did not match AST operation")
	}
	if m.CheckPermission(c, "DROP_TABLE") {
		t.Error("object-specific grant became global")
	}
	for _, bad := range []string{"", "unknown-token"} {
		if m.CheckPermission(bad, "SELECT") {
			t.Error("unknown identity inherited empty-role grants")
		}
	}
	m.RevokeToken(w)
	m.AddToken(w, "writer-reloaded", "writer")
	if m.ValidateToken(w) {
		t.Fatal("revoked token accepted by validator")
	}
	if m.GetTokenRole(w) != "" || m.CheckPermission(w, "SELECT") {
		t.Error("revoked token still authorized after registration")
	}
}
