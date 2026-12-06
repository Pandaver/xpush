package server

import (
	"crypto/rand"
	"encoding/base64"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"xpush/server/internal/config"
)

const (
	packageLifetime    = 30 * time.Minute
	packageRetryWindow = 2 * time.Minute
	maxPackageLinks    = 1000
)

type packageOffer struct {
	URL        string  `json:"url"`
	ExpiresAt  int64   `json:"expires_at"`
	Version    string  `json:"version"`
	UpdateJSON *string `json:"update_json"`
}

type packageLink struct {
	transfer              sync.Mutex // Serialize requests for this link, including the HTTP write.
	device, server, token string
	pin, updateJSON       *string
	created, expires      time.Time
	downloads             int
}

type packageLinks struct {
	mu     sync.Mutex // Protects the map, deadlines and download counts.
	byHash map[string]*packageLink
}

func (links *packageLinks) issue(device, server, token, version string, pin, updateJSON *string, now time.Time) *packageOffer {
	var secret [32]byte
	rand.Read(secret[:])
	key := base64.RawURLEncoding.EncodeToString(secret[:])
	expires := now.Add(packageLifetime)
	links.mu.Lock()
	defer links.mu.Unlock()
	if links.byHash == nil {
		links.byHash = make(map[string]*packageLink)
	}
	if len(links.byHash) >= maxPackageLinks {
		var oldest string
		for hash, link := range links.byHash {
			if oldest == "" || link.created.Before(links.byHash[oldest].created) {
				oldest = hash
			}
		}
		delete(links.byHash, oldest)
	}
	links.byHash[config.Digest(key)] = &packageLink{device: device, server: server, token: token, pin: pin, updateJSON: updateJSON, created: now, expires: expires}
	return &packageOffer{URL: "/pkg/" + key, ExpiresAt: expires.UnixMilli(), Version: version, UpdateJSON: updateJSON}
}

func (s *Server) offerPackage(r *http.Request, device, token string, pin *string) *packageOffer {
	module := s.moduleTemplate()
	if module == nil {
		return nil
	}
	var updateJSON *string
	if s.cfg.ModuleUpdate && pin == nil {
		updateJSON = new(moduleManifestURL(r.Host))
	}
	offer := s.links.issue(device, "wss://"+r.Host+"/ws", token, module.info.Version, pin, updateJSON, time.Now())
	s.log.Info("package_link_created", "device", device, "expires_at", offer.ExpiresAt)
	return offer
}

func (links *packageLinks) invalidate(device string) {
	links.mu.Lock()
	defer links.mu.Unlock()
	for hash, link := range links.byHash {
		if link.device == device {
			delete(links.byHash, hash)
		}
	}
}

func (links *packageLinks) cleanup(now time.Time) {
	links.mu.Lock()
	defer links.mu.Unlock()
	for hash, link := range links.byHash {
		if !now.Before(link.expires) {
			delete(links.byHash, hash)
		}
	}
}

func (links *packageLinks) lookup(hash string) *packageLink {
	links.mu.Lock()
	defer links.mu.Unlock()
	link := links.byHash[hash]
	if link != nil && !time.Now().Before(link.expires) {
		delete(links.byHash, hash)
		return nil
	}
	return link
}

func (links *packageLinks) downloaded(hash string, link *packageLink, now time.Time) {
	links.mu.Lock()
	defer links.mu.Unlock()
	if links.byHash[hash] != link {
		return
	}
	link.downloads++
	if deadline := now.Add(packageRetryWindow); link.downloads == 1 && deadline.Before(link.expires) {
		link.expires = deadline
	}
	if link.downloads == 3 {
		delete(links.byHash, hash)
	}
}

const invalidLink = "下载链接无效或已过期，请回到后台重新生成。"

func packageError(w http.ResponseWriter, r *http.Request, code int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(message)))
	w.WriteHeader(code)
	if r.Method != "HEAD" {
		io.WriteString(w, message)
	}
}

var unsafeFilenameChar = regexp.MustCompile(`[^A-Za-z0-9_-]`)

func (s *Server) downloadPackage(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	key, ok := strings.CutPrefix(r.URL.EscapedPath(), "/pkg/")
	if !ok || len(key) != 43 {
		packageError(w, r, 404, invalidLink)
		return
	}
	if raw, err := base64.RawURLEncoding.Strict().DecodeString(key); err != nil || len(raw) != 32 {
		packageError(w, r, 404, invalidLink)
		return
	}
	if !methodAllowed(w, r.Method, "GET, HEAD") {
		return
	}
	hash := config.Digest(key)
	link := s.links.lookup(hash)
	if link == nil {
		packageError(w, r, 404, invalidLink)
		return
	}
	link.transfer.Lock()
	defer link.transfer.Unlock()
	if s.links.lookup(hash) != link {
		packageError(w, r, 404, invalidLink)
		return
	}
	module := s.moduleTemplate()
	if module == nil {
		packageError(w, r, 503, "服务器上没有可用的模块模板。")
		return
	}
	data, err := module.build(link.updateJSON, link)
	if err != nil {
		s.log.Warn("module_template_invalid")
		packageError(w, r, 503, "服务器上没有可用的模块模板。")
		return
	}
	// Reset, revocation or expiry can occur while the archive is being built.
	if s.links.lookup(hash) != link {
		packageError(w, r, 404, invalidLink)
		return
	}
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	h.Set("Content-Disposition", `attachment; filename="xpush-`+unsafeFilenameChar.ReplaceAllString(link.device, "-")+`.zip"`)
	if r.Method == "GET" {
		if n, err := w.Write(data); err == nil && n == len(data) {
			s.links.downloaded(hash, link, time.Now())
			s.log.Info("package_downloaded", "device", link.device, "ip", s.clientIP(r))
		}
	}
}
