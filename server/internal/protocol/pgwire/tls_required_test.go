package pgwire

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// Verify the server rejects an unencrypted StartupMessage before reading a
// PostgreSQL password or invoking authentication.
func TestHandshakeRequireTLSRejectsBeforePassword(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	deadline := time.Now().Add(2 * time.Second)
	_ = client.SetDeadline(deadline)
	_ = server.SetDeadline(deadline)
	called := false
	result := make(chan error, 1)
	go func() {
		_, err := HandleHandshakeWithOptions(server, HandshakeOptions{RequireTLS: true, Authenticate: func(map[string]string, string) error { called = true; return nil }})
		result <- err
	}()
	header := make([]byte, 8)
	binary.BigEndian.PutUint32(header[:4], uint32(8+len("user\x00test\x00\x00")))
	binary.BigEndian.PutUint32(header[4:], CodeProtocolV3)
	if _, err := client.Write(header); err != nil {
		t.Fatal(err)
	}
	typ, payload, err := ReadMessage(client)
	if err != nil {
		t.Fatal(err)
	}
	if typ != 'E' || !bytes.Contains(payload, []byte("TLS is required")) {
		t.Fatalf("expected FATAL TLS refusal, got %q %q", typ, payload)
	}
	if err = <-result; err == nil || called {
		t.Fatalf("plaintext startup accepted or authentication invoked: %v %v", err, called)
	}
}
