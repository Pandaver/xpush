package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHashPasswordLineAndConfig(t *testing.T) {
	password := " 空格也算密码字符界 "
	encoded, err := HashPassword(strings.NewReader(password + "\r\nignored"))
	if err != nil {
		t.Fatal(err)
	}
	hash, err := ParsePasswordHash(encoded)
	if err != nil || hash.rounds != 600000 || !hash.Matches(password) || hash.Matches(strings.TrimSpace(password)) {
		t.Fatal("password round trip", err)
	}
	again, err := HashPassword(strings.NewReader(password))
	if err != nil || again == encoded {
		t.Fatal("expected fresh salt", err)
	}
	for _, line := range []string{strings.Repeat("界", 9), strings.Repeat("a", 4097)} {
		if _, err := HashPassword(strings.NewReader(line)); err == nil {
			t.Fatal("accepted invalid line")
		}
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	for _, cfg := range []string{"", "admin_password_hash='" + encoded + "'"} {
		if err := os.WriteFile(path, []byte(cfg), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err != nil {
			t.Fatal(err)
		}
	}
	parts := strings.Split(encoded, "$")
	for _, bad := range []string{"", encoded + "$", strings.Replace(encoded, "600000", "99999", 1), strings.Replace(encoded, "600000", "10000001", 1), strings.Replace(encoded, "pbkdf2-sha256", "sha256", 1),
		strings.Replace(encoded, parts[2], base64.RawStdEncoding.EncodeToString(make([]byte, 15)), 1), encoded + "=", encoded[:len(encoded)-2]} {
		if err := os.WriteFile(path, []byte("admin_password_hash='"+bad+"'"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(path); err == nil || (bad != "" && strings.Contains(err.Error(), bad)) {
			t.Fatal("expected redacted validation error")
		}
	}
}
