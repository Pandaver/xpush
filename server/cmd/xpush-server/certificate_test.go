package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"xpush/server/internal/tlsidentity"
)

func certLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestCertificateLifecycle(t *testing.T) {
	dir := t.TempDir()
	var events bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&events, nil))
	cert, err := loadCertificate(dir, log)
	if err != nil {
		t.Fatal(err)
	}
	leaf := cert.Leaf
	key, ok := leaf.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() || leaf.Subject.CommonName != "XPush" ||
		leaf.SerialNumber.BitLen() != 128 || time.Since(leaf.NotBefore).Round(time.Minute) != time.Hour ||
		!leaf.NotAfter.Equal(leaf.NotBefore.AddDate(100, 0, 0)) || leaf.KeyUsage != x509.KeyUsageDigitalSignature ||
		!slices.Equal(leaf.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}) {
		t.Fatal("unexpected certificate profile")
	}
	if err := leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"localhost", "127.0.0.1", "::1"} {
		if err := leaf.VerifyHostname(host); err != nil {
			t.Fatal(err)
		}
	}
	for name, mode := range map[string]os.FileMode{"tls.crt": 0644, "tls.key": 0600} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode().Perm() != mode {
			t.Fatal(name, err)
		}
	}
	next, err := loadCertificate(dir, log)
	if err != nil || !bytes.Equal(leaf.Raw, next.Leaf.Raw) || tlsidentity.Pin(leaf) != tlsidentity.Pin(next.Leaf) ||
		strings.Count(events.String(), "tls_certificate_generated") != 1 {
		t.Fatal("identity changed after restart", err)
	}
	sum := sha256.Sum256(leaf.Raw)
	var octets []string
	for _, b := range sum {
		octets = append(octets, fmt.Sprintf("%02X", b))
	}
	if tlsidentity.Fingerprint(leaf) != strings.Join(octets, ":") {
		t.Fatal("wrong certificate fingerprint")
	}
}

func TestCertificateErrorsPreserveIdentity(t *testing.T) {
	source := t.TempDir()
	if _, err := loadCertificate(source, certLogger()); err != nil {
		t.Fatal(err)
	}
	read := func(dir, name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	other := t.TempDir()
	if _, err := loadCertificate(other, certLogger()); err != nil {
		t.Fatal(err)
	}
	crt, key := read(source, "tls.crt"), read(source, "tls.key")
	for _, tc := range []struct {
		name     string
		crt, key []byte
	}{
		{"cert only", crt, nil}, {"key only", nil, key}, {"bad key", crt, []byte("bad")}, {"bad cert", []byte("bad"), key}, {"mismatch", crt, read(other, "tls.key")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			files := map[string][]byte{"tls.crt": tc.crt, "tls.key": tc.key}
			for name, data := range files {
				if data != nil {
					if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := loadCertificate(dir, certLogger()); err == nil {
				t.Fatal("expected TLS identity error")
			}
			for name, data := range files {
				after, err := os.ReadFile(filepath.Join(dir, name))
				if (data == nil && !os.IsNotExist(err)) || (data != nil && (err != nil || !bytes.Equal(after, data))) {
					t.Fatal("changed", name)
				}
			}
		})
	}
}

func TestCertificatePublicationRollback(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "tls.key")
	if err := os.Symlink("absent", key); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCertificate(dir, certLogger()); err == nil {
		t.Fatal("overwrote dangling link")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "tls.key" || entries[0].Type()&os.ModeSymlink == 0 {
		t.Fatal("incomplete rollback", entries, err)
	}
}

func TestShowPinReadsOnlyFirstCertificate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	var out bytes.Buffer
	if err := showPin(path, &out); err == nil || !strings.Contains(err.Error(), "start") {
		t.Fatal("missing start hint", err)
	}
	cert, err := loadCertificate(dir, certLogger())
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	if _, err := loadCertificate(other, certLogger()); err != nil {
		t.Fatal(err)
	}
	chain, err := os.ReadFile(filepath.Join(other, "tls.crt"))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "tls.crt"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.Write(chain); err != nil {
		t.Fatal(err)
	}
	if err = f.Close(); err != nil {
		t.Fatal(err)
	}
	full, err := loadCertificate(dir, certLogger())
	if err != nil || len(full.Certificate) != 2 {
		t.Fatal("failed to load chain", err)
	}
	if err := os.Remove(filepath.Join(dir, "tls.key")); err != nil {
		t.Fatal(err)
	}
	if err := showPin(path, &out); err != nil || out.String() != tlsidentity.Pin(cert.Leaf)+"\n" {
		t.Fatal("wrong show-pin output", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "xpush.db")); !os.IsNotExist(err) {
		t.Fatal("show-pin created a database")
	}
}
