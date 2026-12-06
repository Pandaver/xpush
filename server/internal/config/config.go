package config

import (
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

type Credential struct {
	Name  string `toml:"name"`
	Token string `toml:"token"`
}
type Device struct {
	ID    string `toml:"id"`
	Token string `toml:"token"`
}

const (
	ModeDirect = "direct"
	ModeProxy  = "proxy"
)

type Config struct {
	Mode              string       `toml:"mode"`
	Missing           bool         `toml:"-"`
	BuiltinModulePath string       `toml:"-"`
	Pin               string       `toml:"-"`
	CertSHA256        string       `toml:"-"`
	ModulePath        string       `toml:"-"`
	AdminPasswordHash string       `toml:"admin_password_hash"`
	Listen            string       `toml:"listen"`
	RateLimit         int          `toml:"rate_limit_per_min"`
	QueueLimit        int          `toml:"queue_limit"`
	UpdateCheck       bool         `toml:"update_check"`
	ModuleUpdate      bool         `toml:"module_update"`
	API               []Credential `toml:"api_tokens"`
	Devices           []Device     `toml:"devices"`
}

func Load(path string) (Config, error) {
	c := Config{Mode: ModeDirect, BuiltinModulePath: "/usr/local/share/xpush/module.zip", Listen: ":8443", RateLimit: 120, QueueLimit: 1000, UpdateCheck: true, ModuleUpdate: true}
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return Config{}, errors.New("cannot read configuration")
	}
	c.Missing = os.IsNotExist(err)
	meta, err := toml.Decode(string(data), &c)
	if err != nil {
		// TOML parser errors may contain the offending line, including secrets.
		return Config{}, errors.New("cannot read or parse configuration")
	}
	if mode := os.Getenv("XPUSH_MODE"); mode != "" {
		c.Mode = mode
	}
	if c.Mode != ModeDirect && c.Mode != ModeProxy {
		return Config{}, errors.New("invalid mode: expected direct or proxy")
	}
	if len(meta.Undecoded()) != 0 || c.Listen == "" || c.RateLimit < 1 || c.QueueLimit < 1 {
		return Config{}, errors.New("invalid configuration fields or limits")
	}
	if meta.IsDefined("admin_password_hash") {
		if _, err := ParsePasswordHash(c.AdminPasswordHash); err != nil {
			return Config{}, err
		}
	}
	keys := make(map[string]bool)
	valid := func(id, token string, ids map[string]bool) bool {
		_, err := hex.DecodeString(token)
		if strings.TrimSpace(id) == "" || ids[id] || len(token) != 64 || err != nil || keys[token] {
			return false
		}
		ids[id], keys[token] = true, true
		return true
	}
	names, devices := map[string]bool{}, map[string]bool{}
	for _, a := range c.API {
		if !valid(a.Name, a.Token, names) {
			return Config{}, errors.New("invalid or duplicate API credential")
		}
	}
	for _, d := range c.Devices {
		if !valid(d.ID, d.Token, devices) {
			return Config{}, errors.New("invalid or duplicate device credential")
		}
	}
	c.ModulePath = filepath.Join(filepath.Dir(path), "module.zip")
	return c, nil
}
