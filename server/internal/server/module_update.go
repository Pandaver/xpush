package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	moduleManifestPath  = "/module/update.json"
	moduleZIPPath       = "/module/update.zip"
	moduleChangelogPath = "/module/changelog.md"
	maxCachedModuleZIPs = 8
	maxModuleChangelog  = 64 << 10
)

func moduleManifestURL(host string) string {
	return "https://" + host + moduleManifestPath
}

func validModuleHost(host string) bool {
	u, err := url.Parse("https://" + host)
	if err != nil || host == "" || u.Host != host || strings.HasSuffix(host, ":") {
		return false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return false
		}
	}
	name := u.Hostname()
	if strings.HasPrefix(host, "[") {
		ip, err := netip.ParseAddr(name)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	name = strings.TrimSuffix(name, ".")
	if len(name) > 253 {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if !domainLabel.MatchString(strings.ToLower(label)) {
			return false
		}
	}
	return true
}

type cachedModuleZIP struct {
	host           string
	withUpdateJSON bool
	data           []byte
}

// The cache belongs to a single template revision. Replacing the template also
// replaces its cache, even when module.prop still reports the same version.
func (m *moduleTemplate) updateZIP(host string, withUpdateJSON bool) ([]byte, error) {
	m.updatesMu.Lock()
	defer m.updatesMu.Unlock()
	for _, entry := range m.updates {
		if entry.host == host && entry.withUpdateJSON == withUpdateJSON {
			return entry.data, nil
		}
	}
	var updateJSON *string
	if withUpdateJSON {
		updateJSON = new(moduleManifestURL(host))
	}
	data, err := m.build(updateJSON, nil)
	if err != nil {
		return nil, err
	}
	if len(m.updates) == maxCachedModuleZIPs {
		m.updates = slices.Delete(m.updates, 0, 1)
	}
	m.updates = append(m.updates, cachedModuleZIP{host, withUpdateJSON, data})
	return data, nil
}

func (m *moduleTemplate) changelogText() ([]byte, error) {
	if m.changelog == nil {
		return []byte("XPush " + m.info.Version + "\n"), nil
	}
	r, err := m.changelog.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, maxModuleChangelog+1))
	if len(data) > maxModuleChangelog {
		end := maxModuleChangelog
		for end > 0 && !utf8.RuneStart(data[end]) {
			end--
		}
		data = data[:end]
	}
	return data, err
}

var unsafeVersionChar = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func (s *Server) publicModule(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-cache")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	if !s.cfg.ModuleUpdate {
		packageError(w, r, 404, "not_found")
		return
	}
	if !methodAllowed(w, r.Method, "GET, HEAD") {
		return
	}
	if !validModuleHost(r.Host) {
		packageError(w, r, 400, "invalid_host")
		return
	}
	module := s.moduleTemplate()
	if module == nil {
		packageError(w, r, 404, "no_module")
		return
	}
	var data []byte
	var err error
	switch r.URL.Path {
	case moduleManifestPath:
		base := "https://" + r.Host
		data, err = json.Marshal(map[string]any{
			"version": module.info.Version, "versionCode": module.info.VersionCode,
			"zipUrl": base + moduleZIPPath + "?update_json=1", "changelog": base + moduleChangelogPath,
		})
		h.Set("Content-Type", "application/json; charset=utf-8")
	case moduleChangelogPath:
		data, err = module.changelogText()
		h.Set("Content-Type", "text/markdown; charset=utf-8")
	case moduleZIPPath:
		data, err = module.updateZIP(r.Host, r.URL.Query().Get("update_json") == "1")
		if err == nil {
			filename := "xpush-" + unsafeVersionChar.ReplaceAllString(module.info.Version, "-") + ".zip"
			h.Set("Content-Disposition", `attachment; filename="`+filename+`"`)
			h.Set("Content-Type", "application/zip")
		}
	}
	if err != nil {
		packageError(w, r, 404, "no_module")
		return
	}
	h.Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method == http.MethodGet {
		w.Write(data)
	}
}
