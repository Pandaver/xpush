package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"

	"xpush/server/internal/tlsidentity"
)

type accessResult struct {
	TLS     *string `json:"tls"`
	Checked bool    `json:"checked"`
	Error   *string `json:"error"`
}

type cachedAccess struct {
	result  accessResult
	expires time.Time
}

type accessCache struct {
	mu     sync.Mutex
	byHost map[string]cachedAccess
}

func (c *accessCache) lookup(host string) (accessResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.byHost[host]
	return entry.result, ok && time.Now().Before(entry.expires)
}

func (c *accessCache) store(host string, result accessResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byHost == nil {
		c.byHost = make(map[string]cachedAccess)
	}
	ttl := 5 * time.Minute
	if result.Error != nil {
		ttl = 30 * time.Second
	}
	if _, exists := c.byHost[host]; !exists && len(c.byHost) >= 64 {
		var earliest string
		var expires time.Time
		for key, entry := range c.byHost {
			if expires.IsZero() || entry.expires.Before(expires) {
				earliest, expires = key, entry.expires
			}
		}
		delete(c.byHost, earliest)
	}
	c.byHost[host] = cachedAccess{result: result, expires: time.Now().Add(ttl)}
}

func (s *Server) accessTLS(ctx context.Context, host string) accessResult {
	if result, ok := s.accessCache.lookup(host); ok {
		return result
	}
	started := time.Now()
	result := s.probeTLS(ctx, host)
	s.accessCache.store(host, result)
	var label string
	if result.Error != nil {
		label = *result.Error
	} else {
		label = *result.TLS
	}
	s.log.Info("access_tls_probe", "host", host, "result", label, "checked", result.Checked, "duration_ms", time.Since(started).Milliseconds())
	return result
}

func (s *Server) probeTLS(ctx context.Context, host string) accessResult {
	name, port, err := net.SplitHostPort(host)
	if err != nil {
		name = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	if port == "" {
		port = "443"
	}
	address := net.JoinHostPort(name, port)
	fallback := accessResult{TLS: new("ca")}
	if ip, err := netip.ParseAddr(name); err == nil {
		fallback.TLS = new("pinned")
		name = ip.WithZone("").String()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := s.dialContext(ctx, "tcp", address)
	if err != nil {
		return fallback
	}
	defer conn.Close()
	client := tls.Client(conn, &tls.Config{
		ServerName: name, NextProtos: []string{"http/1.1"},
		// Negotiate older versions to diagnose them. Verify identity below by SPKI or CA.
		MinVersion: tls.VersionTLS10, InsecureSkipVerify: true,
	})
	if err := client.HandshakeContext(ctx); err != nil {
		return fallback
	}
	state := client.ConnectionState()
	if state.Version < tls.VersionTLS13 {
		return accessResult{Checked: true, Error: new("tls13_required")}
	}
	leaf := state.PeerCertificates[0]
	// Prefer CA validation: a publicly trusted certificate may be renewed with a new key,
	// which would break a pin even when it is this server's own certificate.
	var roots *x509.CertPool
	err = errors.New("no root pool")
	if s.rootPool != nil {
		roots, err = s.rootPool()
	}
	if err == nil {
		chain := x509.NewCertPool()
		for _, cert := range state.PeerCertificates[1:] {
			chain.AddCert(cert)
		}
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, Intermediates: chain, DNSName: name}); err == nil {
			return accessResult{TLS: new("ca"), Checked: true}
		}
	}
	if tlsidentity.Pin(leaf) == s.cfg.Pin {
		return accessResult{TLS: new("pinned"), Checked: true}
	}
	return accessResult{Checked: true, Error: new("unknown_certificate")}
}
