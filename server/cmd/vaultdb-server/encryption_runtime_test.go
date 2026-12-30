package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEncryptionRuntimeRejectsUnsupportedMode(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "server")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	for _, tc := range []struct {
		name, config, field string
	}{
		{"enabled", "  enabled: true\n", "encryption.enabled"},
		{"catalog", "  enabled: false\n  encrypt_catalog: true\n", "encryption.encrypt_catalog"},
		{"wal", "  enabled: false\n  encrypt_wal: true\n", "encryption.encrypt_wal"},
		{"enabled-off-scope", "  enabled: true\n  default_scope: off\n", "encryption.enabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			config := filepath.Join(dir, "vaultdb.yaml")
			data := filepath.Join(dir, "data")
			if err := os.WriteFile(config, []byte("encryption:\n"+tc.config), 0600); err != nil {
				t.Fatal(err)
			}
			pg, hp, mp := runtimeTestPorts(t)
			args := []string{"-config", config, "-data", data, "-port", fmt.Sprint(pg), "-http-port", fmt.Sprint(hp), "-monitor-port", fmt.Sprint(mp)}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Env = tlsRuntimeEnv(false)
			out, err := cmd.CombinedOutput()
			if ctx.Err() != nil || err == nil || !strings.Contains(string(out), tc.field) || !strings.Contains(string(out), "refusing") {
				t.Errorf("expected explicit early refusal for %s: %v; %s", tc.field, err, out)
			}
			if _, err := os.Stat(data); !os.IsNotExist(err) {
				t.Errorf("unsupported encryption opened storage: %v", err)
			}
			healthCtx, healthCancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer healthCancel()
			health := exec.CommandContext(healthCtx, bin, append(args, "-health-check")...)
			health.Env = tlsRuntimeEnv(false)
			out, err = health.CombinedOutput()
			if healthCtx.Err() != nil || err == nil || !strings.Contains(string(out), tc.field) || !strings.Contains(string(out), "refusing") {
				t.Errorf("health-check should reject same configuration: %v; %s", err, out)
			}
		})
	}
	t.Run("disabled-mode-still-starts", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "vaultdb.yaml")
		yaml := "encryption:\n  enabled: false\n  encrypt_catalog: false\n  encrypt_wal: false\n  default_scope: all\n  key_source: passphrase\n"
		if err := os.WriteFile(path, []byte(yaml), 0600); err != nil {
			t.Fatal(err)
		}
		pg, hp, mp := runtimeTestPorts(t)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "-config", path, "-data", filepath.Join(dir, "data"), "-port", fmt.Sprint(pg), "-http-port", fmt.Sprint(hp), "-monitor-port", fmt.Sprint(mp))
		cmd.Env = tlsRuntimeEnv(false)
		if err := cmd.Start(); err != nil {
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
		client := &http.Client{Timeout: 250 * time.Millisecond}
		defer client.CloseIdleConnections()
		for i := 0; i < 50; i++ {
			resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", mp))
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode == http.StatusOK {
					return
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatal("ordinary disabled-encryption server did not become healthy")
	})
}
