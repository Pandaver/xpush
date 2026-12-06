package config

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	t.Setenv("XPUSH_MODE", "")
	path := filepath.Join(t.TempDir(), "config.toml")
	newKey := func() string { var b [32]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }
	api, device := newKey(), newKey()
	body := fmt.Sprintf("[[api_tokens]]\nname='api'\ntoken='%s'\n[[devices]]\nid='phone'\ntoken='%s'\n", api, device)
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(body)
	c, err := Load(path)
	if err != nil || c.Listen != ":8443" || c.RateLimit != 120 || c.QueueLimit != 1000 || !c.UpdateCheck || !c.ModuleUpdate || c.Devices[0].ID != "phone" {
		t.Fatal("invalid defaults", err)
	}
	for _, bad := range []string{strings.Replace(body, device, api, 1), strings.Replace(body, api, "<placeholder>", 1), "rate_limit_per_min=0\n" + body, "queue_limit=-1\n" + body, "unknown_key=7\n" + body, "token='" + api + "\n", body + "[[devices]]\nid='phone'\ntoken='" + newKey() + "'\n"} {
		write(bad)
		if _, err := Load(path); err == nil || strings.Contains(err.Error(), api) {
			t.Fatal("expected redacted configuration error")
		}
	}
}

func TestMissingConfigAndModeOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom.toml")
	t.Setenv("XPUSH_MODE", "")
	c, err := Load(path)
	if err != nil || !c.Missing || !c.UpdateCheck || !c.ModuleUpdate || c.Mode != ModeDirect || c.Listen != ":8443" || c.ModulePath != filepath.Join(filepath.Dir(path), "module.zip") {
		t.Fatal(c, err)
	}
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("mode='proxy'\nupdate_check=false\nmodule_update=false")
	c, err = Load(path)
	if err != nil || c.Mode != ModeProxy || c.Missing || c.UpdateCheck || c.ModuleUpdate {
		t.Fatal(c, err)
	}
	t.Setenv("XPUSH_MODE", "direct")
	c, err = Load(path)
	if err != nil || c.Mode != ModeDirect {
		t.Fatal(c, err)
	}
	t.Setenv("XPUSH_MODE", "invalid")
	if _, err = Load(path); err == nil {
		t.Fatal("accepted invalid XPUSH_MODE")
	}
	t.Setenv("XPUSH_MODE", "")
	write("mode='invalid'")
	if _, err = Load(path); err == nil {
		t.Fatal("accepted invalid mode")
	}
	if _, err = Load(filepath.Dir(path)); err == nil {
		t.Fatal("treated configuration read error as missing")
	}
}
