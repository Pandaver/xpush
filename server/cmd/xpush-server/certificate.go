package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"

	"xpush/server/internal/tlsidentity"
)

func showPin(path string, out io.Writer) error {
	data, err := os.ReadFile(filepath.Join(filepath.Dir(path), "tls.crt"))
	if os.IsNotExist(err) {
		return errors.New("tls.crt not found: start xpush-server once to generate a certificate")
	}
	if err != nil {
		return err
	}
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if block.Type == "CERTIFICATE" {
			leaf, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return fmt.Errorf("parse tls.crt: %w", err)
			}
			_, err = fmt.Fprintln(out, tlsidentity.Pin(leaf))
			return err
		}
	}
	return errors.New("tls.crt contains no PEM certificate")
}

func loadCertificate(dir string, log *slog.Logger) (tls.Certificate, error) {
	crt, key := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	_, certErr := os.Stat(crt)
	_, keyErr := os.Stat(key)
	for _, err := range []error{certErr, keyErr} {
		if err != nil && !os.IsNotExist(err) {
			return tls.Certificate{}, err
		}
	}
	switch {
	case certErr != nil && keyErr != nil:
		if err := generateCertificate(dir, crt, key); err != nil {
			return tls.Certificate{}, fmt.Errorf("generate TLS certificate: %w", err)
		}
		log.Info("tls_certificate_generated")
	case certErr != nil || keyErr != nil:
		return tls.Certificate{}, errors.New("incomplete TLS identity: restore the matching tls.crt and tls.key")
	}
	pair, err := tls.LoadX509KeyPair(crt, key)
	if err != nil {
		return tls.Certificate{}, fmt.Errorf("load tls.crt and tls.key: %w", err)
	}
	for _, der := range pair.Certificate[1:] {
		if _, err := x509.ParseCertificate(der); err != nil {
			return tls.Certificate{}, fmt.Errorf("parse tls.crt chain: %w", err)
		}
	}
	return pair, nil
}

func generateCertificate(dir, crtPath, keyPath string) error {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	var serial [16]byte
	rand.Read(serial[:])
	serial[0] |= 0x80
	start := time.Now().Add(-time.Hour)
	cert := &x509.Certificate{
		SerialNumber: new(big.Int).SetBytes(serial[:]), Subject: pkix.Name{CommonName: "XPush"},
		NotBefore: start, NotAfter: start.AddDate(100, 0, 0),
		DNSNames: []string{"localhost"}, IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return err
	}
	crt, err := tempPEM(dir, &pem.Block{Type: "CERTIFICATE", Bytes: der}, 0644)
	if err != nil {
		return err
	}
	defer os.Remove(crt)
	keyFile, err := tempPEM(dir, &pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(keyFile)
	if err := publishPEM(crt, crtPath); err != nil {
		return err
	}
	if err := publishPEM(keyFile, keyPath); err != nil {
		return errors.Join(err, os.Remove(crtPath))
	}
	return nil
}

func tempPEM(dir string, block *pem.Block, mode os.FileMode) (string, error) {
	f, err := os.CreateTemp(dir, ".tls-*")
	if err != nil {
		return "", err
	}
	err = f.Chmod(mode)
	if err == nil {
		err = pem.Encode(f, block)
	}
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
