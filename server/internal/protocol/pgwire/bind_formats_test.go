package pgwire

import (
	"encoding/binary"
	"testing"

	"vaultdb/internal/core/parser"
)

func TestBindValidatesResultFormats(t *testing.T) {
	server := new(PGWireServer)
	prepared := map[string]preparedStmt{"": {Stmt: &parser.BeginStatement{}}}
	for _, tt := range []struct {
		name string
		tail []byte
		ok   bool
	}{
		{"missing", nil, false}, {"short", []byte{0}, false}, {"negative", []byte{255, 255}, false}, {"short vector", []byte{0, 2, 0, 1}, false},
		{"trailing", []byte{0, 0, 0}, false}, {"unknown", []byte{0, 1, 0, 2}, false}, {"text", []byte{0, 1, 0, 0}, true}, {"binary", []byte{0, 1, 0, 1}, true}, {"default", []byte{0, 0}, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			conn := new(auditCountingConn)
			portals := map[string]portal{}
			if err := server.handleBind(conn, append(make([]byte, 6), tt.tail...), prepared, portals); err != nil {
				if err := sendErrorResponse(conn, err); err != nil {
					t.Fatal(err)
				}
			}
			frame := conn.wire.Bytes()
			want := byte('E')
			if tt.ok {
				want = '2'
			}
			_, created := portals[""]
			if len(frame) < 5 || frame[0] != want || int(binary.BigEndian.Uint32(frame[1:5])) != len(frame)-1 || created != tt.ok {
				t.Fatalf("frame=%x created=%v", frame, created)
			}
		})
	}
}
