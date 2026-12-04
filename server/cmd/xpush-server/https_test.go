package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"xpush/server/internal/protocol"
	"xpush/server/internal/store"
	"xpush/server/internal/tlsidentity"
)

type startupEvents chan map[string]any

func (events startupEvents) Write(p []byte) (int, error) {
	var event map[string]any
	if err := json.Unmarshal(p, &event); err != nil {
		return 0, err
	}
	if event["msg"] == "listening" {
		events <- event
	}
	return len(p), nil
}

func TestHTTPSAndWebSocket(t *testing.T) {
	t.Setenv("XPUSH_MODE", "")
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	secret := store.NewSecret()
	if err := os.WriteFile(path, []byte(fmt.Sprintf("listen='127.0.0.1:0'\n[[devices]]\nid='test'\ntoken='%s'\n", secret)), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	events := make(startupEvents, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, slog.New(slog.NewJSONHandler(events, nil)), path) }()
	var addr string
	select {
	case event := <-events:
		addr = event["address"].(string)
		pair, err := tls.LoadX509KeyPair(filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"))
		if err != nil || event["mode"] != "direct" || event["pin"] != tlsidentity.Pin(pair.Leaf) || event["cert_sha256"] != tlsidentity.Fingerprint(pair.Leaf) {
			cancel()
			t.Fatal("invalid listening log", err)
		}
	case err := <-done:
		cancel()
		t.Fatal("startup", err)
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("startup timeout")
	}
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	pem, err := os.ReadFile(filepath.Join(dir, "tls.crt"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		t.Fatal("no certificate")
	}
	cfg := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	h2 := &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}
	defer h2.CloseIdleConnections()
	client := http.Client{Transport: h2, Timeout: 5 * time.Second}
	resp, err := client.Get("https://" + addr + "/admin/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.ProtoMajor != 2 {
		t.Fatalf("admin: %s over %s", resp.Status, resp.Proto)
	}
	for _, alpn := range []string{"", "http/1.1"} {
		t.Run("upgrade-"+alpn, func(t *testing.T) {
			cfg := cfg.Clone()
			cfg.MaxVersion = tls.VersionTLS12
			cfg.NextProtos = nil
			if alpn != "" {
				cfg.NextProtos = []string{alpn}
			}
			// Send the requested ALPN verbatim, independent of net/http defaults.
			dialer := &tls.Dialer{Config: cfg}
			transport := &http.Transport{DialTLSContext: dialer.DialContext, TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{}}
			defer transport.CloseIdleConnections()
			dial, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			conn, resp, err := websocket.Dial(dial, "wss://"+addr+"/ws", &websocket.DialOptions{
				HTTPClient: &http.Client{Transport: transport}, HTTPHeader: http.Header{"Authorization": {"Bearer " + secret}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			if resp.Proto != "HTTP/1.1" || resp.TLS.NegotiatedProtocol != alpn {
				t.Fatal("unexpected upgrade protocol", resp.Proto, resp.TLS.NegotiatedProtocol)
			}
			if err := protocol.Write(dial, conn, map[string]any{"t": "hello", "v": 1, "ack": 0}); err != nil {
				t.Fatal(err)
			}
			var hello protocol.Response
			if err := protocol.Read(dial, conn, time.Second, &hello); err != nil || hello.Type != "hello_ok" {
				t.Fatal("hello exchange", err)
			}
		})
	}
}

func TestUnwritableDataDirectory(t *testing.T) {
	// /proc exists but rejects new regular files even when tests run as root.
	if _, err := os.Stat("/proc/self"); err != nil {
		t.Skip("requires procfs")
	}
	err := run(t.Context(), certLogger(), "/proc/config.toml")
	if err == nil || !strings.Contains(err.Error(), "sudo chown -R 65532:65532 data") {
		t.Fatal("missing ownership hint", err)
	}
}
