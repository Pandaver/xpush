package server

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"xpush/server/internal/config"
	"xpush/server/internal/protocol"
	"xpush/server/internal/store"
)

type adminClient struct {
	*fixture
	password string
	cookie   *http.Cookie
}

func newAdmin(t *testing.T) *adminClient {
	t.Helper()
	password := token()
	hash, err := config.HashPassword(strings.NewReader(password))
	if err != nil {
		t.Fatal(err)
	}
	return &adminClient{fixture: setupWithHash(t, 120, hash), password: password}
}

func (a *adminClient) call(t *testing.T, method, path, body string, status int, change ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "https://push.example"+path, strings.NewReader(body))
	if a.cookie != nil {
		r.AddCookie(a.cookie)
	}
	r.Header.Set("X-XPush-Admin", "1")
	r.Header.Set("Content-Type", "application/json; charset=utf-8")
	for _, f := range change {
		f(r)
	}
	w := httptest.NewRecorder()
	a.app.ServeHTTP(w, r)
	if w.Code != status {
		t.Fatalf("%s %s: status %d, want %d", method, path, w.Code, status)
	}
	if strings.HasPrefix(path, "/admin") && (w.Header().Get("Content-Security-Policy") != adminCSP || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("X-Content-Type-Options") != "nosniff" || w.Header().Get("X-Frame-Options") != "DENY" || w.Header().Get("Referrer-Policy") != "no-referrer") {
		t.Fatal("missing admin response headers")
	}
	return w
}

func (a *adminClient) signIn(t *testing.T) {
	t.Helper()
	w := a.call(t, "POST", "/admin/api/login", fmt.Sprintf(`{"password":%q}`, a.password), 204)
	cookies := w.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatal("missing cookie")
	}
	a.cookie = cookies[0]
	decoded, err := base64.RawURLEncoding.DecodeString(a.cookie.Value)
	if err != nil || len(decoded) != 32 || a.cookie.Name != "xpush_admin" || a.cookie.Path != "/admin" || !a.cookie.Secure || !a.cookie.HttpOnly || a.cookie.SameSite != http.SameSiteStrictMode || a.cookie.MaxAge != 2592000 {
		t.Fatal("invalid session cookie")
	}
}

func decode[T any](t *testing.T, data []byte) T {
	t.Helper()
	var out T
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func errorCode(t *testing.T, data []byte, want string) {
	t.Helper()
	if got := decode[struct{ Error string }](t, data).Error; got != want {
		t.Fatalf("error %q, want %q", got, want)
	}
}

func TestAdminRoutesAndSecurity(t *testing.T) {
	a := adminClient{fixture: setup(t, 120)}
	for path, mime := range map[string]string{
		"/admin/":         "text/html; charset=utf-8",
		"/admin/app.js":   "text/javascript; charset=utf-8",
		"/admin/theme.js": "text/javascript; charset=utf-8",
		"/admin/app.css":  "text/css; charset=utf-8",
		"/admin/logo.svg": "image/svg+xml",
	} {
		for _, method := range []string{"HEAD", "GET"} {
			w := a.call(t, method, path, "", 200)
			if w.Header().Get("Content-Type") != mime || (w.Body.Len() == 0) != (method == "HEAD") {
				t.Fatal(path, method)
			}
		}
	}
	if w := a.call(t, "GET", "/admin", "", 308); w.Header().Get("Location") != "/admin/" {
		t.Fatal("redirect")
	}
	a.call(t, "POST", "/admin/", "", 405)
	a.call(t, "GET", "/admin/index.html", "", 404)
	a.call(t, "GET", "/admin/api", "", 404)
	b := newAdmin(t)
	noHeader := func(r *http.Request) { r.Header.Del("X-XPush-Admin") }
	for _, origin := range [][]string{{"null"}, {"https://elsewhere"}, {"https://push.example", "https://push.example"}, {"ws://push.example"}, {"http://push.example"}, {":bad"}, {""}} {
		errorCode(t, b.call(t, "POST", "/admin/api/login", "{}", 403, func(r *http.Request) { r.Header["Origin"] = origin }).Body.Bytes(), "bad_origin")
	}
	b.call(t, "POST", "/admin/api/login", "{}", 400, func(r *http.Request) { r.Header.Set("Origin", "https://PUSH.EXAMPLE") })
	b.call(t, "POST", "/admin/api/login", "{}", 403, noHeader)
	b.call(t, "POST", "/admin/api/logout", "", 403, noHeader)
	b.call(t, "POST", "/admin/api/unknown", "{}", 404, noHeader)
	b.call(t, "POST", "/admin/api/session", "{}", 405, noHeader)
	b.call(t, "GET", "/admin/api/overview", "", 401)
	b.call(t, "GET", "/admin/api/session", "", 401)
	for _, bad := range []string{"null", "[]", "{}{}", "{}", `{"password":null}`, `{"password":"", "extra":1}`} {
		b.call(t, "POST", "/admin/api/login", bad, 400)
	}
	b.call(t, "POST", "/admin/api/login", "{}", 415, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") })
	b.call(t, "POST", "/admin/api/login", strings.Repeat(" ", 65537), 413)
	b.call(t, "POST", "/admin/api/logout", "{}", 400)
	b.call(t, "POST", "/admin/api/logout", "", 204)
}

func TestLoginSessionAndRotation(t *testing.T) {
	a := newAdmin(t)
	a.call(t, "POST", "/admin/api/login", `{"password":"wrong"}`, 401)
	a.signIn(t)
	checkSession(t, a, "config")
	old := a.cookie
	a.signIn(t)
	newCookie := a.cookie
	a.cookie = old
	a.call(t, "GET", "/admin/api/session", "", 401)
	a.cookie = newCookie
	changed := newAdmin(t)
	// Open the same database under a different configured password.
	rotated, err := New(a.app.db, changed.app.cfg, a.app.log)
	if err != nil {
		t.Fatal(err)
	}
	client := adminClient{fixture: &fixture{app: rotated}, cookie: newCookie}
	client.call(t, "GET", "/admin/api/session", "", 401)
	w := a.call(t, "POST", "/admin/api/logout", "", 204)
	c := w.Result().Cookies()[0]
	if c.MaxAge != -1 || !c.HttpOnly || !c.Secure || c.Path != "/admin" || c.SameSite != http.SameSiteStrictMode {
		t.Fatal("incorrect cleared cookie")
	}
	a.call(t, "GET", "/admin/api/session", "", 401)
	for _, secret := range []string{a.password, a.app.cfg.AdminPasswordHash, old.Value, newCookie.Value} {
		if strings.Contains(a.logs.String(), secret) {
			t.Fatal("secret logged")
		}
	}
}

func TestLoginLockouts(t *testing.T) {
	a := newAdmin(t)
	a.app.cfg.Mode = "proxy"
	asIP := func(ip string) func(*http.Request) { return func(r *http.Request) { r.Header.Set("X-Real-IP", ip) } }
	const path = "/admin/api/login"
	const wrong = `{"password":""}`
	for range 5 {
		a.call(t, "POST", path, wrong, 401, asIP("::ffff:192.0.2.1"))
	}
	locked := a.call(t, "POST", path, wrong, 429, asIP("192.0.2.1"))
	errBody := decode[struct {
		Error string
		Retry int `json:"retry_after"`
	}](t, locked.Body.Bytes())
	if errBody.Error != "too_many_attempts" || errBody.Retry < 899 || locked.Header().Get("Retry-After") != strconv.Itoa(errBody.Retry) {
		t.Fatal(errBody)
	}
	for i := 0; i < 15; i++ {
		a.call(t, "POST", path, wrong, 401, asIP(fmt.Sprintf("192.0.2.%d", i+2)))
	}
	for range 3 {
		if w := a.call(t, "POST", path, wrong, 429, asIP("198.51.100.9")); w.Header().Get("Retry-After") == "" {
			t.Fatal("missing retry")
		}
	}
	if strings.Count(a.logs.String(), `"scope":"global"`) != 1 {
		t.Fatal("expected one global lock event")
	}
	// Move only the oldest global failure outside the rolling minute.
	a.app.login.global[0] = time.Now().Add(-time.Minute)
	a.call(t, "POST", path, fmt.Sprintf(`{"password":%q}`, a.password), 204, asIP("192.0.2.2"))
	if len(a.app.login.byIP["192.0.2.2"]) != 0 {
		t.Fatal("success retained IP failures")
	}
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "[::ffff:192.0.2.99]:443"
	for _, h := range [][]string{{"bad"}, {"1.1.1.1", "2.2.2.2"}} {
		req.Header["X-Real-Ip"] = h
		if a.app.clientIP(req) != "192.0.2.99" {
			t.Fatal("did not use normalized peer")
		}
	}
}

type tokenResult struct {
	Token string
	Item  store.Token
}
type deviceResult struct {
	Token string
	Item  store.Device
}

func TestAdminTokenLifecycle(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	const tokens = "/admin/api/tokens"
	for _, tc := range []struct{ json, code string }{{"{}", "invalid_name"}, {`{"name":"x\u0001x"}`, "invalid_name"}, {`{"name":"x","packages":null}`, "invalid_packages"}, {`{"name":"x","packages":["bad"]}`, "invalid_packages"}, {`{"name":"x","expires_at":0}`, "invalid_expires_at"}} {
		errorCode(t, a.call(t, "POST", tokens, tc.json, 400).Body.Bytes(), tc.code)
	}
	b := decode[tokenResult](t, a.call(t, "POST", tokens, `{"name":" 测试 ","packages":["com.app","com.alt","com.app"]}`, 201).Body.Bytes())
	raw, err := hex.DecodeString(b.Token)
	if err != nil || len(raw) != 32 || b.Token != strings.ToLower(b.Token) || b.Item.Prefix != b.Token[:6] || b.Item.Name != "测试" || !slices.Equal(b.Item.Packages, []string{"com.app", "com.alt"}) {
		t.Fatal("incorrect token representation")
	}
	path := tokens + "/" + strconv.FormatInt(b.Item.ID, 10)
	for _, id := range []string{"0", "-1", "abc"} {
		a.call(t, "PATCH", tokens+"/"+id, "{}", 404)
	}
	a.call(t, "PATCH", path, "{}", 400)
	errorCode(t, a.call(t, "PATCH", path, `{"name":"first"}`, 409).Body.Bytes(), "name_taken")
	for _, tc := range []struct {
		method, path, body string
		status             int
		code               string
	}{
		{"GET", "/api/missing", "", 404, "not_found"}, {"GET", "/api/send", "", 405, "method_not_allowed"}, {"GET", "/api/devices", "", 403, "token_restricted"},
		{"POST", "/api/send", `{"to":"bad","title":"x"}`, 400, "invalid_to"}, {"POST", "/api/cancel", `{"to":"com.other","collapse_id":"x","device":"absent"}`, 403, "package_not_allowed"},
		{"POST", "/api/send", `{"to":"com.other","title":"x","icon":"missing"}`, 403, "package_not_allowed"},
		{"POST", "/api/send", `{"to":"com.app","title":"x","device":"one"}`, 200, ""}} {
		data := a.request(t, tc.method, tc.path, b.Token, "application/json", []byte(tc.body), tc.status)
		if tc.code != "" {
			errorCode(t, data, tc.code)
		}
	}
	expiry := time.Now().Add(500 * time.Millisecond)
	updated := decode[tokenResult](t, a.call(t, "PATCH", path, fmt.Sprintf(`{"expires_at":%d}`, expiry.UnixMilli()), 200).Body.Bytes()).Item
	if updated.Uses != 7 || updated.LastUsedAt == nil || updated.Sent != 1 {
		t.Fatal(updated)
	}
	time.Sleep(time.Until(expiry))
	a.request(t, "GET", "/api/stats", b.Token, "", nil, 401)
	a.call(t, "PATCH", path, `{"packages":[],"expires_at":null}`, 200)
	a.request(t, "GET", "/api/stats", b.Token, "", nil, 200)
	if list := a.call(t, "GET", tokens, "", 200).Body.Bytes(); !b.Item.Viewable || bytes.Contains(list, []byte(b.Token)) || bytes.Contains(list, []byte(config.Digest(b.Token))) {
		t.Fatal("token list leaks or hides the secret")
	}
	errorCode(t, a.call(t, "POST", path+"/reveal", "{}", 400).Body.Bytes(), "invalid_input")
	errorCode(t, a.call(t, "POST", path+"/reveal", identityBody("wrong-password", ""), 401).Body.Bytes(), "bad_password")
	errorCode(t, a.call(t, "POST", tokens+"/999/reveal", identityBody(a.password, ""), 404).Body.Bytes(), "not_found")
	if got := decode[struct{ Token string }](t, a.call(t, "POST", path+"/reveal", identityBody(a.password, ""), 200).Body.Bytes()).Token; got != b.Token {
		t.Fatal("revealed a different token")
	}
	if !strings.Contains(a.logs.String(), "admin_token_revealed") {
		t.Fatal("reveal not logged")
	}
	revoked := decode[tokenResult](t, a.call(t, "POST", path+"/revoke", "", 200).Body.Bytes()).Item
	again := decode[tokenResult](t, a.call(t, "POST", path+"/revoke", "", 200).Body.Bytes()).Item
	if revoked.RevokedAt == nil || again.RevokedAt == nil || *revoked.RevokedAt != *again.RevokedAt {
		t.Fatal("revocation timestamp changed")
	}
	a.call(t, "PATCH", path, `{"name":"new"}`, 409)
	errorCode(t, a.call(t, "POST", path+"/reveal", identityBody(a.password, ""), 409).Body.Bytes(), "revoked")
	if revoked.Viewable {
		t.Fatal("revoked token viewable")
	}
	a.request(t, "GET", "/api/stats", b.Token, "", nil, 401)
	list := a.call(t, "GET", tokens, "", 200).Body.Bytes()
	if bytes.Contains(list, []byte(b.Token)) || bytes.Contains(list, []byte(config.Digest(b.Token))) || strings.Contains(a.logs.String(), b.Token) {
		t.Fatal("token disclosure")
	}
}

func TestAdminDeviceSessionsAndQueue(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	const devices = "/admin/api/devices"
	const path = devices + "/one"
	w := a.call(t, "POST", devices, `{"id":"new","name":" 手机 "}`, 201)
	item := decode[deviceResult](t, w.Body.Bytes())
	if len(item.Token) != 64 || item.Item.Name != "手机" || item.Item.Prefix != item.Token[:6] {
		t.Fatal("invalid device response")
	}
	a.call(t, "POST", devices, `{"id":"bad.id"}`, 400)
	a.call(t, "POST", devices, `{"id":"one"}`, 409)
	a.call(t, "PATCH", path, "{}", 400)
	a.call(t, "PATCH", path, `{"name":null}`, 400)
	active := a.dial(t)
	hello(t, active, "", 0)
	waiting := a.dial(t)
	a.call(t, "POST", "/admin/api/send", `{"to":"com.app","title":"private title","device":"one"}`, 200)
	read(t, active, "msg")
	orig := a.device
	reset := decode[deviceResult](t, a.call(t, "POST", path+"/reset", "", 200).Body.Bytes())
	if reset.Item.Online || reset.Item.Pending != 1 || reset.Item.Source != "config" {
		t.Fatal(reset.Item)
	}
	for _, conn := range []*websocket.Conn{active, waiting} {
		var frame protocol.Response
		if err := protocol.Read(t.Context(), conn, time.Second, &frame); err == nil {
			t.Fatal("old device still connected")
		}
	}
	a.request(t, "GET", "/ws", orig, "", nil, 401)
	a.device = reset.Token
	next := a.dial(t)
	hello(t, next, "", 0)
	read(t, next, "msg")
	a.call(t, "POST", path+"/revoke", "{}", 400)
	revoked := decode[deviceResult](t, a.call(t, "POST", path+"/revoke", "", 200).Body.Bytes()).Item
	again := decode[deviceResult](t, a.call(t, "POST", path+"/revoke", "", 200).Body.Bytes()).Item
	if revoked.Pending != 0 || revoked.Online || revoked.RevokedAt == nil || again.RevokedAt == nil || *revoked.RevokedAt != *again.RevokedAt {
		t.Fatal(revoked)
	}
	var frame protocol.Response
	if err := protocol.Read(t.Context(), next, time.Second, &frame); err == nil {
		t.Fatal("revoked device connected")
	}
	a.request(t, "GET", "/ws", a.device, "", nil, 401)
	a.call(t, "PATCH", path, `{"name":" retired "}`, 200)
	a.call(t, "POST", devices, `{"id":"one"}`, 409)
	for _, id := range []string{"new", "two"} {
		a.call(t, "POST", devices+"/"+id+"/revoke", "", 200)
	}
	for _, tc := range []struct{ op, body string }{{"send", `{"to":"com.app","title":"x"}`}, {"cancel", `{"to":"com.app","collapse_id":"x"}`}} {
		errorCode(t, a.call(t, "POST", "/admin/api/"+tc.op, tc.body, 409).Body.Bytes(), "no_devices")
		errorCode(t, a.request(t, "POST", "/api/"+tc.op, a.api, "application/json", []byte(tc.body), 409), "no_devices")
	}
	w = a.call(t, "GET", "/admin/api/overview", "", 200)
	overview := decode[struct {
		Devices []store.Device
		Recent  []store.Recent
		Series  []store.Hour
	}](t, w.Body.Bytes())
	if overview.Devices == nil || len(overview.Devices) != 0 || len(overview.Series) != 24 || len(overview.Recent) != 1 || overview.Recent[0].State != "dropped" || *overview.Recent[0].Token != "后台" {
		t.Fatal(overview)
	}
	restored := decode[deviceResult](t, a.call(t, "POST", path+"/reset", "", 200).Body.Bytes()).Item
	if restored.RevokedAt != nil || restored.CreatedAt != revoked.CreatedAt || restored.Name != "retired" || restored.Pending != 0 {
		t.Fatal(restored)
	}
	logs := a.logs.String()
	if !strings.Contains(logs, `"msg":"dropped"`) || !strings.Contains(logs, `"reason":"revoked"`) || strings.Contains(logs, "private title") || strings.Contains(logs, reset.Token) {
		t.Fatal("incorrect device audit log")
	}
}

func TestAdminIconsAndBodyRules(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	const icons = "/admin/api/icons"
	a.call(t, "GET", icons, "x", 400)
	for _, op := range []string{"send", "cancel"} {
		a.call(t, "POST", "/admin/api/"+op, "", 415, func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") })
		a.call(t, "POST", "/admin/api/"+op, strings.Repeat(" ", 65537), 413)
		a.call(t, "POST", "/admin/api/"+op, `{"extra":1}`, 400)
	}
	png := pngBytes(t, 17, 19)
	var sha string
	for _, name := range []string{"z", "a"} {
		w := a.call(t, "PUT", icons+"/"+name, string(png), 200, func(r *http.Request) { r.Header.Set("Content-Type", "image/png") })
		sha = decode[struct{ SHA string }](t, w.Body.Bytes()).SHA
	}
	list := decode[struct{ Icons []store.IconInfo }](t, a.call(t, "GET", icons, "", 200).Body.Bytes()).Icons
	if len(list) != 2 || list[0] != (store.IconInfo{Name: "a", SHA: sha, Bytes: len(png), Width: 17, Height: 19}) {
		t.Fatal(list)
	}
	w := a.call(t, "GET", icons+"/a", "", 200)
	if w.Header().Get("Content-Type") != "image/png" || !bytes.Equal(w.Body.Bytes(), png) {
		t.Fatal("PNG response")
	}
	for _, name := range []string{".", "..", "bad%20name"} {
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			errorCode(t, a.call(t, method, icons+"/"+name, "", 400).Body.Bytes(), "invalid_icon_name")
		}
		a.request(t, "PUT", "/api/icons/"+name, a.api, "image/png", png, 400)
	}
	a.call(t, "DELETE", icons+"/a", "{}", 400)
	a.call(t, "DELETE", icons+"/a", "", 204)
	a.call(t, "GET", icons+"/a", "", 404)
	a.call(t, "DELETE", icons+"/a", "", 404)
	a.call(t, "DELETE", icons+"/z", "", 204)
	data, err := a.app.db.Icon(t.Context(), sha)
	if err != nil || !bytes.Equal(data, png) {
		t.Fatal("lost icon bytes", err)
	}
}

func TestRevokeDuringConcurrentSends(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	start := make(chan struct{})
	var senders sync.WaitGroup
	for i := range 12 {
		senders.Go(func() {
			<-start
			body := `{"to":"com.app","title":"test"}`
			if i%2 == 0 {
				body = `{"to":"com.app","title":"test","device":"one"}`
			}
			r := httptest.NewRequest("POST", "https://push.example/api/send", strings.NewReader(body))
			r.Header.Set("Authorization", "Bearer "+a.api)
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			a.app.ServeHTTP(w, r)
			if w.Code != 200 && !(i%2 == 0 && w.Code == 400 && strings.Contains(w.Body.String(), "unknown_device")) {
				t.Errorf("unexpected send status %d", w.Code)
			}
		})
	}
	close(start)
	a.call(t, "POST", "/admin/api/devices/one/revoke", "", 200)
	senders.Wait()
	devices := decode[struct{ Devices []store.Device }](t, a.call(t, "GET", "/admin/api/devices", "", 200).Body.Bytes()).Devices
	if len(devices) != 2 || devices[0].ID != "one" || devices[0].RevokedAt == nil || devices[0].Pending != 0 || devices[1].Pending != 6 {
		t.Fatal(devices)
	}
}

func TestLimitsCleanupAndExpiry(t *testing.T) {
	a := newAdmin(t)
	now := time.Now()
	a.app.login.byIP = map[string][]time.Time{"ip": {now.Add(-17 * time.Minute), now.Add(-16 * time.Minute), now.Add(-15 * time.Minute), now.Add(-14 * time.Minute), now.Add(-13 * time.Minute)}}
	if _, wait := a.app.login.verifyLocked("ip", func() bool { t.Fatal("verification during lock"); return true }, a.app.log); wait <= 0 || wait > 2*time.Minute {
		t.Fatal(wait)
	}
	a.app.login.cleanup(now.Add(3 * time.Minute))
	if len(a.app.login.byIP) != 0 {
		t.Fatal("expired login record retained")
	}
	for i := range 10000 {
		a.app.login.byIP[strconv.Itoa(i)] = []time.Time{now.Add(time.Duration(i) * time.Nanosecond)}
	}
	a.app.login.verifyLocked("new", func() bool { return false }, a.app.log)
	if len(a.app.login.byIP) != 10000 || a.app.login.byIP["0"] != nil {
		t.Fatal("IP eviction")
	}
	a.app.hits[1] = []time.Time{now.Add(-2 * time.Minute)}
	a.app.hits[2] = []time.Time{now}
	a.app.Cleanup(t.Context())
	if len(a.app.hits) != 1 || a.app.hits[2] == nil {
		t.Fatal("rate limits cleanup")
	}
}

func TestClientIPByMode(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.RemoteAddr = "[::ffff:192.0.2.4]:443"
	req.Header.Set("X-Real-IP", "198.51.100.1")
	for mode, want := range map[string]string{"": "192.0.2.4", "direct": "192.0.2.4", "other": "192.0.2.4", "proxy": "198.51.100.1"} {
		s := Server{cfg: config.Config{Mode: mode}}
		if got := s.clientIP(req); got != want {
			t.Fatalf("mode %q: %s", mode, got)
		}
	}
}
