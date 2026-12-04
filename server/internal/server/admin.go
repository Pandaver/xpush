package server

import (
	"bytes"
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"xpush/server/internal/config"
	"xpush/server/internal/store"
)

//go:embed adminui
var pages embed.FS

const adminCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

var pageTypes = map[string]string{
	"index.html": "text/html; charset=utf-8",
	"app.js":     "text/javascript; charset=utf-8",
	"app.css":    "text/css; charset=utf-8",
	"logo.svg":   "image/svg+xml",
}

func methodAllowed(w http.ResponseWriter, method, allowed string) bool {
	if slices.Contains(strings.Split(allowed, ", "), method) {
		return true
	}
	w.Header().Set("Allow", allowed)
	fail(w, 405, "method_not_allowed")
	return false
}

func (s *Server) admin(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", adminCSP)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
	if strings.HasPrefix(r.URL.Path, "/admin/api/") {
		s.adminAPI(w, r)
		return
	}
	if !methodAllowed(w, r.Method, "GET, HEAD") {
		return
	}
	if r.URL.Path == "/admin" {
		http.Redirect(w, r, "/admin/", 308)
		return
	}
	file := strings.TrimPrefix(r.URL.Path, "/admin/")
	if file == "index.html" {
		fail(w, 404, "not_found")
		return
	}
	if file == "" {
		file = "index.html"
	}
	kind, ok := pageTypes[file]
	if !ok {
		fail(w, 404, "not_found")
		return
	}
	data, err := pages.ReadFile("adminui/" + file)
	if err != nil {
		fail(w, 500, "page_unavailable")
		return
	}
	h.Set("Content-Type", kind)
	h.Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method == "GET" {
		w.Write(data)
	}
}

type adminRoute struct {
	endpoint string
	key      string
	tokenID  int64
	methods  string
}

func matchAdmin(path string) adminRoute {
	parts := strings.Split(strings.TrimPrefix(path, "/admin/api/"), "/")
	route := adminRoute{endpoint: parts[0]}
	if len(parts) == 1 {
		switch route.endpoint {
		case "login", "logout", "send", "cancel", "setup", "password":
			route.methods = "POST"
		case "session", "overview", "icons", "module", "server":
			route.methods = "GET"
		case "devices", "tokens":
			route.methods = "GET, POST"
		}
		return route
	}
	key, err := url.PathUnescape(parts[1])
	if err != nil {
		return adminRoute{}
	}
	route.key = key
	switch route.endpoint {
	case "icons":
		route.endpoint = "icon"
		route.methods = "GET, PUT, DELETE"
		if len(parts) > 2 {
			route.key = strings.Join(parts[1:], "/")
		}
	case "tokens", "devices":
		if key == "" {
			return adminRoute{}
		}
		if route.endpoint == "tokens" {
			id, err := strconv.ParseUint(key, 10, 63)
			if err != nil || id == 0 {
				return adminRoute{}
			}
			route.tokenID = int64(id)
		}
		switch {
		case len(parts) == 2:
			route.methods = "PATCH"
		case len(parts) == 3 && (parts[2] == "revoke" || (parts[0] == "devices" && parts[2] == "reset")):
			route.methods = "POST"
			route.endpoint += "/" + parts[2]
		}
	}
	return route
}

func validOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	u, err := url.Parse(origins[0])
	return err == nil && u.Scheme == "https" && u.Host != "" && strings.EqualFold(u.Host, r.Host)
}

func (s *Server) adminAPI(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	s.login.mu.RLock()
	password := s.password
	s.login.mu.RUnlock()
	if password.source == "" && path != "/admin/api/setup" {
		deadline := s.started.Add(SetupWindow)
		if time.Now().Before(deadline) {
			reply(w, 503, map[string]any{"error": "setup_required", "setup_deadline": deadline.UnixMilli()})
		} else {
			fail(w, 503, "setup_expired")
		}
		return
	}
	rt := matchAdmin(path)
	if rt.methods == "" {
		fail(w, 404, "not_found")
		return
	}
	if !methodAllowed(w, r.Method, rt.methods) {
		return
	}
	if (r.Method != "GET" && !slices.Equal(r.Header.Values("X-XPush-Admin"), []string{"1"})) || !validOrigin(r) {
		fail(w, 403, "bad_origin")
		return
	}
	if rt.endpoint != "login" && rt.endpoint != "logout" && rt.endpoint != "session" && rt.endpoint != "setup" {
		if !s.requireSession(w, r, password.tag) {
			return
		}
	}
	if r.Method == "GET" || r.Method == "DELETE" || rt.endpoint == "logout" || strings.Contains(rt.endpoint, "/") {
		var b [1]byte
		if n, err := io.ReadFull(r.Body, b[:]); n != 0 || err != io.EOF {
			fail(w, 400, "invalid_input")
			return
		}
	}
	switch rt.endpoint {
	case "setup":
		s.setupAdmin(w, r, password)
	case "password":
		s.changeAdminPassword(w, r, password)
	case "login":
		s.loginAdmin(w, r)
	case "logout":
		s.logoutAdmin(w, r)
	case "session":
		if s.requireSession(w, r, password.tag) {
			reply(w, 200, map[string]string{"version": Version, "password_source": password.source})
		}
	case "send", "cancel":
		s.enqueue(w, r, rt.endpoint == "cancel", store.TokenAuth{})
	case "server":
		reply(w, 200, map[string]any{"version": Version, "mode": s.cfg.Mode, "pin": s.directValue(s.cfg.Pin), "cert_sha256": s.directValue(s.cfg.CertSHA256)})
	case "overview":
		s.overview(w, r)
	case "module":
		if module := s.moduleTemplate(); module != nil {
			reply(w, 200, module.info)
		} else {
			fail(w, 404, "no_module")
		}
	case "tokens", "tokens/revoke":
		s.adminTokens(w, r, rt)
	case "devices", "devices/reset", "devices/revoke":
		s.adminDevices(w, r, rt)
	case "icons", "icon":
		s.adminIcons(w, r, rt)
	}
}

func (s *Server) directValue(value string) *string {
	if s.cfg.Mode == config.ModeDirect {
		return &value
	}
	return nil
}

func (s *Server) requireSession(w http.ResponseWriter, r *http.Request, tag string) bool {
	hash := cookieHash(r)
	if hash != "" {
		ok, err := s.db.Session(r.Context(), hash, tag, time.Now())
		if err != nil {
			s.dbError(w, err)
			return false
		}
		if ok {
			return true
		}
	}
	fail(w, 401, "unauthorized")
	return false
}

func adminJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || kind != "application/json" {
		fail(w, 415, "unsupported_content_type")
		return false
	}
	data, ok := readBody(w, r, 64<<10)
	if !ok {
		return false
	}
	data = bytes.Trim(data, " \t\r\n")
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if len(data) == 0 || data[0] != '{' || !utf8.Valid(data) || dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		fail(w, 400, "invalid_input")
		return false
	}
	return true
}

func (s *Server) adminError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sql.ErrNoRows):
		fail(w, 404, "not_found")
	case errors.Is(err, store.ErrRevoked):
		fail(w, 409, "revoked")
	case errors.Is(err, store.ErrNameTaken):
		fail(w, 409, "name_taken")
	case errors.Is(err, store.ErrIDTaken):
		fail(w, 409, "id_taken")
	default:
		s.dbError(w, err)
	}
}

func (s *Server) deviceList(ctx context.Context, active bool, id string, now time.Time) ([]store.Device, error) {
	devices, err := s.db.Devices(ctx, active, id, now)
	if err != nil {
		return nil, err
	}
	for i := range devices {
		d := &devices[i]
		if sl := s.slot(d.ID, false); sl != nil && d.RevokedAt == nil {
			d.ConnectedSince = sl.since()
			d.Online = d.ConnectedSince != nil
		}
	}
	return devices, nil
}

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ctx, now := r.Context(), time.Now()
	devices, err := s.deviceList(ctx, true, "", now)
	if err != nil {
		s.dbError(w, err)
		return
	}
	stats, err := s.db.Stats(ctx, now)
	if err != nil {
		s.dbError(w, err)
		return
	}
	hours, recent, size, err := s.db.History(ctx, now)
	if err != nil {
		s.dbError(w, err)
		return
	}
	server := map[string]any{"version": Version, "started_at": s.started.UnixMilli(), "rate_limit_per_min": s.cfg.RateLimit, "queue_limit": s.cfg.QueueLimit, "db_bytes": size}
	reply(w, 200, map[string]any{"server": server, "devices": devices, "stats": stats, "series": hours, "recent": recent})
}

func (s *Server) adminIcons(w http.ResponseWriter, r *http.Request, rt adminRoute) {
	ctx := r.Context()
	if rt.endpoint == "icons" {
		icons, err := s.db.Icons(ctx)
		if err != nil {
			s.dbError(w, err)
			return
		}
		reply(w, 200, map[string]any{"icons": icons})
		return
	}
	if !validIconName(rt.key) {
		fail(w, 400, "invalid_icon_name")
		return
	}
	switch r.Method {
	case "PUT":
		s.putIcon(w, r, rt.key)
	case "DELETE":
		if err := s.db.DeleteIcon(ctx, rt.key); err != nil {
			s.adminError(w, err)
			return
		}
		s.log.Info("admin_icon_deleted", "name", rt.key)
		w.WriteHeader(204)
	case "GET":
		data, err := s.db.NamedIcon(ctx, rt.key)
		if err != nil {
			s.adminError(w, err)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(data)
	}
}
