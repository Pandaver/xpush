package config

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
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

type Config struct {
	Listen     string       `toml:"listen"`
	RateLimit  int          `toml:"rate_limit_per_min"`
	QueueLimit int          `toml:"queue_limit"`
	API        []Credential `toml:"api_tokens"`
	Devices    []Device     `toml:"devices"`
}

func Load(path string) (Config, error) {
	c := Config{Listen: ":8080", RateLimit: 120, QueueLimit: 1000}
	meta, err := toml.DecodeFile(path, &c)
	if err != nil {
		// TOML parser errors may contain the offending line, including secrets.
		return Config{}, errors.New("cannot read or parse configuration")
	}
	if len(meta.Undecoded()) != 0 || c.Listen == "" || c.RateLimit < 1 || c.QueueLimit < 1 || len(c.API) == 0 || len(c.Devices) == 0 {
		return Config{}, errors.New("invalid configuration fields, limits or empty credentials")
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
	return c, nil
}

type Auth struct {
	ids    []string
	hashes [][32]byte
}

func (a *Auth) Add(id, token string) {
	a.ids = append(a.ids, id)
	a.hashes = append(a.hashes, sha256.Sum256([]byte(token)))
}

func (a *Auth) Match(header string) string {
	scheme, token, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return ""
	}
	got := sha256.Sum256([]byte(token))
	id := ""
	for i, want := range a.hashes {
		if subtle.ConstantTimeCompare(got[:], want[:]) == 1 {
			id = a.ids[i]
		}
	}
	return id
}
