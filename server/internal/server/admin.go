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

	"xpush/server/internal/store"
)

//go:embed adminui
var pages embed.FS

const adminCSP = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data: blob:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

var pageTypes = map[string]string{
	"index.html": "text/html; charset=utf-8",
	"app.js":     "text/javascript; charset=utf-8",
	"theme.js":   "text/javascript; charset=utf-8",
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
		case "login", "logout", "send", "cancel", "setup", "password", "login-options", "totp", "passkeys":
			route.methods = "POST"
		case "session", "overview", "history", "icons", "module", "server", "security", "update", "fcm":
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
	case "totp":
		if len(parts) == 2 && slices.Contains([]string{"secret", "disable", "recovery-codes"}, key) {
			route.endpoint += "/" + key
			route.methods = "POST"
		}
	case "passkeys":
		if len(parts) != 2 {
			return adminRoute{}
		}
		if key == "options" {
			route.endpoint = "passkeys/options"
			route.methods = "POST"
			break
		}
		id, err := strconv.ParseUint(key, 10, 63)
		if err != nil || id == 0 {
			return adminRoute{}
		}
		route.endpoint = "passkey"
		route.tokenID = int64(id)
		route.methods = "PATCH, DELETE"
	case "fcm":
		switch {
		case len(parts) == 2:
			route.methods = "GET, DELETE"
		case len(parts) == 3 && slices.Contains([]string{"reconnect", "enable", "disable", "allow"}, parts[2]):
			route.methods = "POST"
			route.endpoint = "fcm/" + parts[2]
		default:
			return adminRoute{}
		}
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
		case len(parts) == 3 && (parts[2] == "revoke" || (parts[0] == "devices" && parts[2] == "reset") || (parts[0] == "tokens" && parts[2] == "reveal")):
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
	return err == nil && u.Scheme == "https" && u.Host != "" && origins[0] == "https://"+u.Host &&
		strings.EqualFold(strings.TrimSuffix(u.Host, ":443"), strings.TrimSuffix(r.Host, ":443"))
}

func (s *Server) adminAPI(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()
	if path == "/admin/api/login" {
		audit := &loginAudit{ResponseWriter: w, method: "password"}
		defer func() {
			args := []any{"ip", s.clientIP(r), "ok", audit.reason == "", "method", audit.method}
			if audit.reason != "" {
				args = append(args, "reason", audit.reason)
			}
			s.log.Info("admin_login", args...)
		}()
		w = audit
	}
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
	if rt.endpoint != "login" && rt.endpoint != "login-options" && rt.endpoint != "logout" && rt.endpoint != "session" && rt.endpoint != "setup" {
		if !s.requireSession(w, r, password.tag) {
			return
		}
	}
	if r.Method == "GET" || r.Method == "DELETE" || slices.Contains([]string{"logout", "login-options", "totp/secret", "tokens/revoke", "devices/reset", "devices/revoke", "fcm/reconnect", "fcm/enable", "fcm/disable"}, rt.endpoint) {
		var b [1]byte
		if n, err := io.ReadFull(r.Body, b[:]); n != 0 || err != io.EOF {
			fail(w, 400, "invalid_input")
			return
		}
	}
	switch rt.endpoint {
	case "setup":
		s.setupAdmin(w, r, password)
	case "login", "password", "security", "totp", "totp/secret", "totp/disable", "totp/recovery-codes", "passkeys/options", "passkeys", "passkey", "tokens/reveal":
		s.securityAPI(w, r, rt, password)
	case "login-options":
		s.loginOptions(w, r)
	case "logout":
		s.logoutAdmin(w, r)
	case "session":
		if s.requireSession(w, r, password.tag) {
			reply(w, 200, map[string]string{"version": Version, "password_source": password.source})
		}
	case "send", "cancel":
		s.enqueue(w, r, rt.endpoint == "cancel", store.TokenAuth{})
	case "server":
		reply(w, 200, map[string]any{
			"version": Version, "mode": s.cfg.Mode, "pin": s.cfg.Pin,
			"cert_sha256": s.cfg.CertSHA256, "access": s.accessTLS(r.Context(), r.Host),
		})
	case "overview":
		s.overview(w, r)
	case "update":
		s.adminUpdate(w, r)
	case "history":
		s.history(w, r)
	case "module":
		if module := s.moduleTemplate(); module != nil {
			reply(w, 200, struct {
				moduleInfo
				PublicUpdate bool `json:"public_update"`
			}{module.info, s.cfg.ModuleUpdate})
		} else {
			fail(w, 404, "no_module")
		}
	case "tokens", "tokens/revoke":
		s.adminTokens(w, r, rt)
	case "devices", "devices/reset", "devices/revoke":
		s.adminDevices(w, r, rt)
	case "icons", "icon":
		s.adminIcons(w, r, rt)
	case "fcm", "fcm/reconnect", "fcm/enable", "fcm/disable", "fcm/allow":
		s.adminFCM(w, r, rt)
	}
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
	if !strictObject(data, dst) {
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
			d.FCMCapable = sl.fcmCapable()
		}
	}
	return devices, nil
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := store.HistoryFilter{Device: q.Get("device"), State: q.Get("state"), Package: q.Get("pkg"), Source: q.Get("source")}
	switch f.State {
	case "", "pending", "delivered", "failed", "recalled", "dropped":
	default:
		fail(w, 400, "invalid_state")
		return
	}
	switch f.Source {
	case "", "api", "fcm":
	default:
		fail(w, 400, "invalid_source")
		return
	}
	page, _ := strconv.ParseInt(q.Get("page"), 10, 64)
	size, _ := strconv.ParseInt(q.Get("size"), 10, 64)
	result, err := s.db.ListHistory(r.Context(), time.Now(), f, page, size)
	if err != nil {
		s.dbError(w, err)
		return
	}
	reply(w, 200, result)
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
	fcm, err := s.fcmOverview(ctx, now, hours[0].T)
	if err != nil {
		s.dbError(w, err)
		return
	}
	server := map[string]any{"version": Version, "started_at": s.started.UnixMilli(), "rate_limit_per_min": s.cfg.RateLimit, "queue_limit": s.cfg.QueueLimit, "db_bytes": size}
	reply(w, 200, map[string]any{"server": server, "devices": devices, "stats": stats, "series": hours, "recent": recent, "fcm": fcm})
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

func strictObject(raw []byte, dst any) bool {
	raw = bytes.Trim(raw, " \t\r\n")
	if len(raw) == 0 || raw[0] != '{' || !utf8.Valid(raw) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	return dec.Decode(dst) == nil && dec.Decode(new(any)) == io.EOF
}
