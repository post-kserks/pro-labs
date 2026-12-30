package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func testTLSRuntimeCert(t *testing.T, dir string) (string, string, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "VaultDB test"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := filepath.Join(dir, "cert.pem")
	k := filepath.Join(dir, "key.pem")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err = os.WriteFile(cert, certPEM, 0600); err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(k, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), 0600); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(certPEM) {
		t.Fatal("cert pool")
	}
	return cert, k, roots
}

func runtimeTestPorts(t *testing.T) (int, int, int) {
	t.Helper()
	var listeners []net.Listener
	var ports []int
	for i := 0; i < 3; i++ {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, l)
		ports = append(ports, l.Addr().(*net.TCPAddr).Port)
	}
	for _, l := range listeners {
		l.Close()
	}
	return ports[0], ports[1], ports[2]
}

func tlsRuntimeEnv(enabled bool) []string {
	var env []string
	for _, s := range os.Environ() {
		if !strings.HasPrefix(s, "VAULTDB_") {
			env = append(env, s)
		}
	}
	if enabled {
		return append(env, "VAULTDB_AUTH_ENABLED=true", "VAULTDB_API_TOKENS=synthetic-test-token", "VAULTDB_AUTH_SECRET=local-test-secret-only")
	}
	return append(env, "VAULTDB_AUTH_ENABLED=false")
}

func TestTLSRuntimeYAML(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "server")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	for _, mode := range []struct {
		name          string
		enforce, auth bool
	}{{"enforce", true, false}, {"require-token-tls", false, true}} {
		t.Run(mode.name, func(t *testing.T) { checkTLSRuntime(t, bin, mode.enforce, mode.auth) })
	}
}

func checkTLSRuntime(t *testing.T, bin string, enforce, authEnabled bool) {
	dir := t.TempDir()
	cert, key, roots := testTLSRuntimeCert(t, dir)
	pg, hp, mp := runtimeTestPorts(t)
	cfg := filepath.Join(dir, "tls.yaml")
	yaml := fmt.Sprintf("server:\n  host: 127.0.0.1\n  port: %d\n  http_port: %d\n  monitor_port: %d\n  tls:\n    enabled: true\n    enforce: %t\n    min_version: '1.3'\n    cert_file: %q\n    key_file: %q\nauth:\n  enabled: %t\n  require_tls_for_token: %t\nstorage:\n  data_dir: %q\n", pg, hp, mp, enforce, cert, key, authEnabled, authEnabled, filepath.Join(dir, "data"))
	if err := os.WriteFile(cfg, []byte(yaml), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-config", cfg)
	cmd.Env = tlsRuntimeEnv(authEnabled)
	log, err := os.Create(filepath.Join(dir, "server.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd.Stdout = log
	cmd.Stderr = log
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	defer func() {
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}()
	for _, port := range []int{hp, mp, pg} {
		ready := false
		for i := 0; i < 100; i++ {
			c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
			if err == nil {
				c.Close()
				ready = true
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !ready {
			t.Fatalf("listener %d not started", port)
		}
	}
	tlsCfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13, ServerName: "127.0.0.1"}
	secure := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{TLSClientConfig: tlsCfg}}
	defer secure.CloseIdleConnections()
	plain := &http.Client{Timeout: 2 * time.Second}
	for _, port := range []int{hp, mp} {
		url := fmt.Sprintf("127.0.0.1:%d/health", port)
		resp, err := secure.Get("https://" + url)
		if err != nil {
			t.Errorf("HTTPS %d: %v", port, err)
		} else {
			resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Errorf("HTTPS %d status %d", port, resp.StatusCode)
			}
		}
		resp, err = plain.Get("http://" + url)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				t.Errorf("plaintext health accepted on %d", port)
			}
		}
		old := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MaxVersion: tls.VersionTLS12}}}
		if resp, err = old.Get("https://" + url); err == nil {
			resp.Body.Close()
			t.Errorf("TLS 1.2 accepted on %d", port)
		}
		old.CloseIdleConnections()
	}
	if authEnabled {
		for _, c := range []struct {
			scheme, token string
			want          int
		}{{"https", "", 401}, {"https", "synthetic-test-token", 200}, {"http", "synthetic-test-token", 400}} {
			req, err := http.NewRequest(http.MethodGet, fmt.Sprintf("%s://127.0.0.1:%d/admin/security-status", c.scheme, hp), nil)
			if err != nil {
				t.Fatal(err)
			}
			if c.token != "" {
				req.Header.Set("Authorization", "Bearer "+c.token)
			}
			resp, err := secure.Do(req)
			if err != nil {
				t.Errorf("%s admin probe: %v", c.scheme, err)
				continue
			}
			resp.Body.Close()
			if resp.StatusCode != c.want {
				t.Errorf("%s admin probe status %d want %d", c.scheme, resp.StatusCode, c.want)
			}
		}
	}
	user := "postgres"
	if authEnabled {
		user = "postgres:synthetic-test-token"
	}
	pgURL := fmt.Sprintf("postgres://%s@127.0.0.1:%d/default?sslmode=disable", user, pg)
	if c, err := pgx.Connect(ctx, pgURL); err == nil {
		c.Close(ctx)
		t.Error("PGWire plaintext accepted")
	}
	pc, err := pgx.ParseConfig(pgURL)
	if err != nil {
		t.Fatal(err)
	}
	pc.TLSConfig = tlsCfg.Clone()
	pc.Fallbacks = nil
	if c, err := pgx.ConnectConfig(ctx, pc); err != nil {
		t.Errorf("PGWire TLS 1.3 failed: %v", err)
	} else {
		var n string
		if err = c.QueryRow(ctx, "SELECT 1").Scan(&n); err != nil || n != "1" {
			t.Errorf("TLS query: %q %v", n, err)
		}
		c.Close(ctx)
	}
	pc.TLSConfig = &tls.Config{RootCAs: roots, MaxVersion: tls.VersionTLS12, ServerName: "127.0.0.1"}
	if c, err := pgx.ConnectConfig(ctx, pc); err == nil {
		c.Close(ctx)
		t.Error("PGWire TLS 1.2 accepted")
	}
	health := exec.CommandContext(ctx, bin, "-config", cfg, "-health-check")
	health.Env = tlsRuntimeEnv(authEnabled)
	if out, err := health.CombinedOutput(); err != nil {
		t.Errorf("configured HTTPS health check: %v %s", err, out)
	}
	legacy := exec.CommandContext(ctx, bin, "-health-check", "-monitor-port", fmt.Sprint(mp))
	legacy.Env = tlsRuntimeEnv(false)
	if out, err := legacy.CombinedOutput(); err != nil {
		t.Errorf("legacy HTTPS health check: %v %s", err, out)
	}
	wrongCert, wrongKey, _ := testTLSRuntimeCert(t, t.TempDir())
	wrong := exec.CommandContext(ctx, bin, "-config", cfg, "-health-check", "-tls-cert", wrongCert, "-tls-key", wrongKey)
	wrong.Env = tlsRuntimeEnv(authEnabled)
	if out, err := wrong.CombinedOutput(); err == nil || !strings.Contains(string(out), "certificate does not match") {
		t.Errorf("wrong certificate pin: %v %s", err, out)
	}
}

func TestTLSRuntimeStartupRejectsUnsafeConfig(t *testing.T) {
	dir := t.TempDir()
	cert, _, _ := testTLSRuntimeCert(t, dir)
	bin := filepath.Join(dir, "server")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build %v %s", err, out)
	}
	for _, c := range []struct {
		name, yaml, want string
		args             []string
	}{
		{"partial-cli", "", "both certificate", []string{"-tls-cert", cert}},
		{"bad-pair", "", "failed to load TLS key pair", []string{"-tls-cert", cert, "-tls-key", filepath.Join(dir, "missing-key.pem")}},
		{"missing-config", "", "failed to load config", []string{"-config", filepath.Join(dir, "missing.yaml")}},
		{"mtls", "auth:\n  mtls_enabled: true\n", "refusing requested mTLS", nil},
		{"token-without-tls", "auth:\n  enabled: true\n  require_tls_for_token: true\n", "requires configured TLS", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := t.TempDir()
			data := filepath.Join(d, "data")
			args := append([]string{"-data", data}, c.args...)
			if c.yaml != "" {
				path := filepath.Join(d, "config.yaml")
				if err := os.WriteFile(path, []byte(c.yaml), 0600); err != nil {
					t.Fatal(err)
				}
				args = append(args, "-config", path)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Env = tlsRuntimeEnv(c.name == "token-without-tls")
			out, err := cmd.CombinedOutput()
			if err == nil || ctx.Err() != nil || !strings.Contains(string(out), c.want) {
				t.Fatalf("expected early refusal %q: %v %s", c.want, err, out)
			}
			if _, err = os.Stat(data); !os.IsNotExist(err) {
				t.Fatalf("startup opened storage: %v", err)
			}
		})
	}
}
