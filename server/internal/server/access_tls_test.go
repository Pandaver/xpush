package server

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"xpush/server/internal/tlsidentity"
)

func probeCert(t *testing.T, parent *tls.Certificate, ca bool, until time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: time.Now().Add(-24 * time.Hour), NotAfter: until,
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true, IsCA: ca,
	}
	if ca {
		cert.KeyUsage |= x509.KeyUsageCertSign
	} else {
		cert.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
		cert.DNSNames = []string{"push.example"}
		cert.IPAddresses = []net.IP{net.ParseIP("192.0.2.1")}
	}
	signer, issuer := key, cert
	if parent != nil {
		signer, issuer = parent.PrivateKey.(*ecdsa.PrivateKey), parent.Leaf
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, issuer, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

// Route each logical address to an in-memory TLS server without DNS or external traffic.
func probeRoutes(routes map[string]*tls.Config) func(context.Context, string, string) (net.Conn, error) {
	return func(_ context.Context, network, address string) (net.Conn, error) {
		cfg := routes[address]
		if cfg == nil || network != "tcp" {
			return nil, errors.New("connection refused")
		}
		client, peer := net.Pipe()
		go func() {
			defer peer.Close()
			tls.Server(peer, cfg).Handshake()
		}()
		return client, nil
	}
}

func probeEndpoint(cert tls.Certificate, version uint16) *tls.Config {
	return &tls.Config{Certificates: []tls.Certificate{cert}, MaxVersion: version}
}

func withProbeRoots(s *Server, root tls.Certificate) {
	pool := x509.NewCertPool()
	pool.AddCert(root.Leaf)
	s.rootPool = func() (*x509.CertPool, error) { return pool, nil }
}

func checkAccess(t *testing.T, data []byte, kind string, checked bool, failure string) {
	t.Helper()
	want := map[string]any{"tls": nil, "checked": checked, "error": nil}
	if kind != "" {
		want["tls"] = kind
	}
	if failure != "" {
		want["error"] = failure
	}
	got := decode[map[string]any](t, data)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("access = %v, want %v", got, want)
	}
}

func TestAccessTLS(t *testing.T) {
	until := time.Now().Add(time.Hour)
	root := probeCert(t, nil, true, until)
	intermediate := probeCert(t, &root, true, until)
	valid := probeCert(t, &intermediate, false, until)
	valid.Certificate = append(valid.Certificate, intermediate.Leaf.Raw)
	expired := probeCert(t, &root, false, time.Now().Add(-time.Hour))
	own := probeCert(t, nil, false, until)
	untrusted := probeCert(t, nil, false, until)
	for _, tc := range []struct {
		name, host, address string
		config              *tls.Config
		kind, failure       string
	}{
		{"own key ignores SAN", "[2001:db8::1]:8443", "[2001:db8::1]:8443", probeEndpoint(own, tls.VersionTLS13), "pinned", ""},
		{"trusted domain", "push.example", "push.example:443", probeEndpoint(valid, tls.VersionTLS13), "ca", ""},
		{"trusted IP", "192.0.2.1:8443", "192.0.2.1:8443", probeEndpoint(valid, tls.VersionTLS13), "ca", ""},
		{"foreign self signed", "push.example", "push.example:443", probeEndpoint(untrusted, tls.VersionTLS13), "", "unknown_certificate"},
		{"wrong DNS SAN", "alias.example", "alias.example:443", probeEndpoint(valid, tls.VersionTLS13), "", "unknown_certificate"},
		{"wrong IP SAN", "192.0.2.2", "192.0.2.2:443", probeEndpoint(valid, tls.VersionTLS13), "", "unknown_certificate"},
		{"expired", "push.example", "push.example:443", probeEndpoint(expired, tls.VersionTLS13), "", "unknown_certificate"},
		{"old TLS", "push.example", "push.example:443", probeEndpoint(valid, tls.VersionTLS12), "", "tls13_required"},
		{"unreachable domain", "push.example:8443", "push.example:8443", nil, "ca", ""},
		{"unreachable IPv4", "192.0.2.1", "192.0.2.1:443", nil, "pinned", ""},
		{"unreachable IPv6", "[2001:db8::1]", "[2001:db8::1]:443", nil, "pinned", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{log: slog.New(slog.DiscardHandler)}
			s.cfg.Pin = tlsidentity.Pin(own.Leaf)
			withProbeRoots(s, root)
			s.dialContext = probeRoutes(map[string]*tls.Config{tc.address: tc.config})
			got, err := json.Marshal(s.accessTLS(t.Context(), tc.host))
			if err != nil {
				t.Fatal(err)
			}
			checkAccess(t, got, tc.kind, tc.config != nil, tc.failure)
		})
	}
}

func TestAccessCacheExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		own := probeCert(t, nil, false, time.Now().Add(time.Hour))
		endpoint := probeEndpoint(own, tls.VersionTLS13)
		oldTLS := probeEndpoint(own, tls.VersionTLS12)
		s := &Server{log: slog.New(slog.DiscardHandler)}
		s.cfg.Pin = tlsidentity.Pin(own.Leaf)
		for _, tc := range []struct {
			host   string
			config *tls.Config
			ttl    time.Duration
		}{
			{"success", endpoint, 5 * time.Minute}, {"fallback", nil, 5 * time.Minute}, {"error", oldTLS, 30 * time.Second},
		} {
			calls := 0
			dial := probeRoutes(map[string]*tls.Config{tc.host + ":443": tc.config})
			s.dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
				calls++
				return dial(ctx, network, address)
			}
			first := s.accessTLS(t.Context(), tc.host)
			time.Sleep(tc.ttl - time.Nanosecond)
			if got := s.accessTLS(t.Context(), tc.host); !reflect.DeepEqual(got, first) || calls != 1 {
				t.Fatalf("%s cache miss before expiry", tc.host)
			}
			time.Sleep(time.Nanosecond)
			s.accessTLS(t.Context(), tc.host)
			if calls != 2 {
				t.Fatalf("%s did not expire", tc.host)
			}
		}
		s.dialContext = probeRoutes(nil)
		for i := range 65 {
			s.accessTLS(t.Context(), fmt.Sprintf("host%d", i))
		}
		if len(s.accessCache.byHost) != 64 {
			t.Fatal("incorrect cache capacity")
		}
	})
}

func TestAccessTLSDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &Server{log: slog.New(slog.DiscardHandler)}
		s.dialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			time.Sleep(3 * time.Second)
			client, peer := net.Pipe()
			go func() {
				defer peer.Close()
				io.Copy(io.Discard, peer)
			}()
			return client, nil
		}
		start := time.Now()
		got := s.accessTLS(t.Context(), "push.example")
		if time.Since(start) != 5*time.Second || got.Checked || got.Error != nil || got.TLS == nil || *got.TLS != "ca" {
			t.Fatal("dial and handshake must share one five-second deadline")
		}
	})
}

func TestAccessTLSPrefersCAForOwnTrustedCertificate(t *testing.T) {
	until := time.Now().Add(time.Hour)
	root := probeCert(t, nil, true, until)
	valid := probeCert(t, &root, false, until)
	s := &Server{log: slog.New(slog.DiscardHandler)}
	s.cfg.Pin = tlsidentity.Pin(valid.Leaf)
	withProbeRoots(s, root)
	s.dialContext = probeRoutes(map[string]*tls.Config{"push.example:443": probeEndpoint(valid, tls.VersionTLS13)})
	got, err := json.Marshal(s.accessTLS(t.Context(), "push.example"))
	if err != nil {
		t.Fatal(err)
	}
	checkAccess(t, got, "ca", true, "")
}
