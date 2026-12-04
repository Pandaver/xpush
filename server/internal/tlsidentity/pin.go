package tlsidentity

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"strings"
)

const Prefix = "sha256//"

func Pin(leaf *x509.Certificate) string {
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	return Prefix + base64.StdEncoding.EncodeToString(sum[:])
}

func Fingerprint(leaf *x509.Certificate) string {
	sum := sha256.Sum256(leaf.Raw)
	return strings.ReplaceAll(fmt.Sprintf("% X", sum[:]), " ", ":")
}

func ValidPin(pin string) bool {
	value, ok := strings.CutPrefix(pin, Prefix)
	if !ok || len(value) != base64.StdEncoding.EncodedLen(sha256.Size) {
		return false
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(value)
	return err == nil && len(raw) == sha256.Size
}
