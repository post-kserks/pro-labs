package main

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// runHealthCheck probes loopback without credentials. With a configured TLS
// pair, pin its leaf certificate and never fall back to plaintext. A legacy
// invocation without TLS settings can autodetect the local HTTPS listener;
// this fallback reports liveness only, not remote identity.
func runHealthCheck(monitorPort int, configuredTLS *tls.Config) int {
	clientTLS := &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12} // #nosec G402 -- local probe, pin when configured
	schemes := []string{"http", "https"}
	if configuredTLS != nil {
		if len(configuredTLS.Certificates) == 0 || len(configuredTLS.Certificates[0].Certificate) == 0 {
			fmt.Fprintln(os.Stderr, "health check failed: no configured certificate")
			return 1
		}
		leaf := configuredTLS.Certificates[0].Certificate[0]
		clientTLS.MinVersion = configuredTLS.MinVersion
		clientTLS.VerifyConnection = func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || !bytes.Equal(state.PeerCertificates[0].Raw, leaf) {
				return fmt.Errorf("health check certificate does not match configured certificate")
			}
			return nil
		}
		schemes = []string{"https"}
	}
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: clientTLS}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	var lastErr error
	for _, scheme := range schemes {
		resp, err := client.Get(fmt.Sprintf("%s://127.0.0.1:%d/health", scheme, monitorPort))
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return 0
		}
		lastErr = fmt.Errorf("status=%d body=%s", resp.StatusCode, string(body))
	}
	fmt.Fprintf(os.Stderr, "health check failed: %v\n", lastErr)
	return 1
}

func envBool(name string, fallback bool) bool {
	value := strings.TrimSpace(strings.ToLower(os.Getenv(name)))
	if value == "" {
		return fallback
	}
	switch value {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}
