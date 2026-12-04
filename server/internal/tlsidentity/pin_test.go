package tlsidentity

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"testing"
)

func TestSharedVector(t *testing.T) {
	const certificate = `-----BEGIN CERTIFICATE-----
MIIBrDCCAVGgAwIBAgIUAbgFVWnUR0QnYeOY+qEyo08BpSQwCgYIKoZIzj0EAwIw
HDEaMBgGA1UEAwwRWFB1c2ggdGVzdCB2ZWN0b3IwIBcNMjYxMjA0MTQzNzA0WhgP
MjEyNjExMTAxNDM3MDRaMBwxGjAYBgNVBAMMEVhQdXNoIHRlc3QgdmVjdG9yMFkw
EwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEZYPczziRCJCFh62OR96rl0wM8u5yR/64
yOTVER3UVFUV+xB3UP0Xln0HLh95/wxqqUefhWVLZD5cvSHaysuR4qNvMG0wHQYD
VR0OBBYEFPsbs3W8WXawj85vtl+Sa7uEwVB0MB8GA1UdIwQYMBaAFPsbs3W8WXaw
j85vtl+Sa7uEwVB0MA8GA1UdEwEB/wQFMAMBAf8wGgYDVR0RBBMwEYIJbG9jYWxo
b3N0hwR/AAABMAoGCCqGSM49BAMCA0kAMEYCIQDk/JNBAT8AaBgSMAJvBnVv68a7
apZPDUi3KJHgsJkI8gIhALWuKnobyp1fKDHaw+VlY6BVeVZvJ5x5CVgngotA3dKO
-----END CERTIFICATE-----`
	block, _ := pem.Decode([]byte(certificate))
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	const want = "sha256//L57ykVZd6LeaooxArB3YjdCZ6pVhGY0O19g5d7JHRSA="
	der, err := x509.MarshalPKIXPublicKey(leaf.PublicKey)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(der)
	if Pin(leaf) != want || !ValidPin(want) || base64.StdEncoding.EncodeToString(sum[:]) != strings.TrimPrefix(want, Prefix) {
		t.Fatal("SPKI pin differs from shared vector")
	}
}

func TestCanonicalPin(t *testing.T) {
	for i := 0; i < 256; i++ {
		var digest [32]byte
		digest[31] = byte(i)
		if !ValidPin(Prefix + base64.StdEncoding.EncodeToString(digest[:])) {
			t.Fatal("rejected digest ending in", i)
		}
	}
	for _, pin := range []string{"", strings.Repeat("A", 43) + "=", Prefix + strings.Repeat("A", 42) + "B=", Prefix + strings.Repeat("A", 42) + "==", Prefix + strings.Repeat("A", 43) + "=\n"} {
		if ValidPin(pin) {
			t.Fatal("accepted invalid pin")
		}
	}
}
