package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"xpush/server/internal/store"
)

const (
	setupPath    = "/admin/api/setup"
	passwordPath = "/admin/api/password"
)

func checkSession(t *testing.T, a *adminClient, source string) {
	t.Helper()
	w := a.call(t, "GET", "/admin/api/session", "", 200)
	got := decode[map[string]string](t, w.Body.Bytes())
	if got["version"] != "0.15.0" || got["password_source"] != source {
		t.Fatal(got)
	}
}

func TestSetupWindow(t *testing.T) {
	a := adminClient{fixture: setup(t, 120)}
	deadline := a.app.started.Add(30 * time.Minute)
	if !strings.Contains(a.logs.String(), `"msg":"admin_setup_open"`) || !strings.Contains(a.logs.String(), deadline.UTC().Format(time.RFC3339Nano)) {
		t.Fatal("missing setup deadline in startup log")
	}
	for _, method := range []string{"GET", "HEAD"} {
		w := a.call(t, method, "/", "", 302)
		if w.Header().Get("Location") != "/admin/" || (method == "HEAD" && w.Body.Len() != 0) {
			t.Fatal(method, "root redirect")
		}
	}
	a.call(t, "GET", "/unknown", "", 404)
	noHeader := func(r *http.Request) { r.Header.Del("X-XPush-Admin") }
	for _, expired := range []bool{false, true} {
		if expired {
			a.app.started = time.Now().Add(-SetupWindow)
		}
		for _, path := range []string{"session", "login", "password", "logout", "devices", "unknown", "setup/"} {
			w := a.call(t, "POST", "/admin/api/"+path, "", 503, noHeader)
			body := decode[struct {
				Error    string
				Deadline *int64 `json:"setup_deadline"`
			}](t, w.Body.Bytes())
			if expired {
				if body.Error != "setup_expired" || body.Deadline != nil {
					t.Fatal(path, body)
				}
			} else if body.Error != "setup_required" || body.Deadline == nil || *body.Deadline != deadline.UnixMilli() {
				t.Fatal(path, body)
			}
		}
	}
	errorCode(t, a.call(t, "POST", setupPath, "{}", 403).Body.Bytes(), "setup_expired")
}

func TestSetupValidationAndRace(t *testing.T) {
	a := adminClient{fixture: setup(t, 120)}
	a.call(t, "GET", setupPath, "", 405)
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("X-XPush-Admin") },
		func(r *http.Request) { r.Header.Set("Origin", "https://elsewhere") },
	} {
		errorCode(t, a.call(t, "POST", setupPath, "{}", 403, change).Body.Bytes(), "bad_origin")
	}
	a.call(t, "POST", setupPath, "{}", 415, func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") })
	a.call(t, "POST", setupPath, strings.Repeat(" ", 65537), 413)
	for _, body := range []string{"{}", `{"password":null}`, `{"password":1}`, `{"password":"","extra":1}`} {
		errorCode(t, a.call(t, "POST", setupPath, body, 400).Body.Bytes(), "invalid_input")
	}
	setupToken := a.app.setupToken
	for _, password := range []string{"", strings.Repeat("界", 9), strings.Repeat("界", 342)} {
		errorCode(t, a.call(t, "POST", setupPath, fmt.Sprintf(`{"password":%q,"token":%q}`, password, setupToken), 400).Body.Bytes(), "invalid_password")
	}
	if len(a.app.login.global) != 0 {
		t.Fatal("setup counted as login failure")
	}
	passwords := []string{strings.Repeat("界", 10), strings.Repeat("a", 1024)}
	var responses [2]*httptest.ResponseRecorder
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i, password := range passwords {
		wg.Go(func() {
			r := httptest.NewRequest("POST", setupPath, strings.NewReader(fmt.Sprintf(`{"password":%q,"token":%q}`, password, setupToken)))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-XPush-Admin", "1")
			responses[i] = httptest.NewRecorder()
			<-start
			a.app.ServeHTTP(responses[i], r)
		})
	}
	close(start)
	wg.Wait()
	var successes int
	for i, w := range responses {
		switch w.Code {
		case 204:
			successes++
			a.cookie = w.Result().Cookies()[0]
			a.password = passwords[i]
		case 409:
			errorCode(t, w.Body.Bytes(), "already_set")
		default:
			t.Fatal(w.Code)
		}
	}
	if successes != 1 {
		t.Fatal("successful setups", successes)
	}
	checkSession(t, &a, "database")
	a.signIn(t)
	errorCode(t, a.call(t, "POST", setupPath, "{}", 409).Body.Bytes(), "already_set")
}

func TestDatabasePasswordChange(t *testing.T) {
	a := adminClient{fixture: setup(t, 120), password: token()}
	a.app.cfg.Mode = "proxy"
	initial := a.call(t, "POST", setupPath, fmt.Sprintf(`{"password":%q,"token":%q}`, a.password, a.app.setupToken), 204).Result().Cookies()[0]
	a.call(t, "POST", passwordPath, "{}", 401)
	a.signIn(t)
	second := a.cookie
	newPassword := token()
	change := fmt.Sprintf(`{"current":%q,"new":%q}`, a.password, newPassword)
	badIP := func(r *http.Request) { r.Header.Set("X-Real-IP", "192.0.2.2") }
	for range 4 {
		errorCode(t, a.call(t, "POST", passwordPath, `{"current":"wrong","new":"unused-valid-password"}`, 401, badIP).Body.Bytes(), "bad_password")
	}
	a.call(t, "POST", "/admin/api/login", `{"password":""}`, 401, badIP)
	for _, path := range []string{passwordPath, "/admin/api/login"} {
		body := change
		if path != passwordPath {
			body = fmt.Sprintf(`{"password":%q}`, a.password)
		}
		w := a.call(t, "POST", path, body, 429, badIP)
		errorCode(t, w.Body.Bytes(), "too_many_attempts")
		if w.Header().Get("Retry-After") == "" {
			t.Fatal("missing retry interval")
		}
	}
	checkSession(t, &a, "database")
	a.call(t, "POST", passwordPath, change, 403, func(r *http.Request) { r.Header.Del("X-XPush-Admin") })
	a.call(t, "POST", passwordPath, `{"current":"only"}`, 400)
	errorCode(t, a.call(t, "POST", passwordPath, fmt.Sprintf(`{"current":%q,"new":"short"}`, a.password), 400).Body.Bytes(), "invalid_password")
	fresh := a.call(t, "POST", passwordPath, change, 204).Result().Cookies()[0]
	for _, old := range []*http.Cookie{initial, second} {
		a.cookie = old
		errorCode(t, a.call(t, "GET", "/admin/api/session", "", 401).Body.Bytes(), "unauthorized")
	}
	a.cookie = fresh
	checkSession(t, &a, "database")
	// Reload the stored password and use the session minted by the change.
	restarted, err := New(a.app.db, a.app.cfg, a.app.log)
	if err != nil {
		t.Fatal(err)
	}
	b := adminClient{fixture: &fixture{app: restarted}, password: newPassword, cookie: fresh}
	checkSession(t, &b, "database")
	errorCode(t, b.call(t, "POST", "/admin/api/login", fmt.Sprintf(`{"password":%q}`, a.password), 401).Body.Bytes(), "bad_password")
	b.signIn(t)
	b.call(t, "POST", passwordPath, fmt.Sprintf(`{"current":%q,"new":%q}`, newPassword, newPassword), 204)
	for _, secret := range []string{a.password, newPassword, initial.Value, second.Value, fresh.Value} {
		if strings.Contains(a.logs.String(), secret) {
			t.Fatal("secret in audit log")
		}
	}
	for _, event := range []string{"admin_setup", "admin_password_changed"} {
		if !strings.Contains(a.logs.String(), `"msg":"`+event+`"`) {
			t.Fatal("missing audit event", event)
		}
	}
}

func TestConfiguredPasswordOverridesDatabase(t *testing.T) {
	a := newAdmin(t)
	// An explicitly stored empty hash must fail validation if selected.
	err := a.app.db.SetAdminPassword(t.Context(), "", true, store.AdminSession{Hash: token(), Created: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	cfg := a.app.cfg
	app, err := New(a.app.db, cfg, a.app.log)
	if err != nil {
		t.Fatal(err)
	}
	b := adminClient{fixture: &fixture{app: app}, password: a.password}
	errorCode(t, b.call(t, "POST", setupPath, "{}", 409).Body.Bytes(), "already_set")
	b.signIn(t)
	checkSession(t, &b, "config")
	errorCode(t, b.call(t, "POST", passwordPath, "{}", 409).Body.Bytes(), "password_managed_by_config")
	cfg.AdminPasswordHash = ""
	if _, err := New(a.app.db, cfg, a.app.log); err == nil {
		t.Fatal("accepted invalid database hash")
	}
}

func TestSetupTokenRotationAndLimits(t *testing.T) {
	for _, mode := range []string{"direct", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			a := adminClient{fixture: setup(t, 120)}
			cfg := a.app.cfg
			cfg.Mode = mode
			restarted, err := New(a.app.db, cfg, a.app.log)
			if err != nil {
				t.Fatal(err)
			}
			old := a.app.setupToken
			a.app = restarted
			fresh := restarted.setupToken
			if len(fresh) < 20 || fresh == old || !strings.Contains(a.logs.String(), `"msg":"setup_token","token":"`+fresh+`"`) {
				t.Fatal("missing or reused setup token")
			}
			resp := a.call(t, "GET", "/admin/api/session", "", 503)
			if strings.Contains(resp.Body.String(), fresh) {
				t.Fatal("setup token disclosed over HTTP")
			}
			password := token()
			for i := 0; i < 5; i++ {
				body := fmt.Sprintf(`{"password":%q}`, password)
				if i > 0 {
					body = fmt.Sprintf(`{"password":%q,"token":%q}`, password, old)
				}
				errorCode(t, a.call(t, "POST", setupPath, body, 403).Body.Bytes(), "bad_setup_token")
			}
			body := fmt.Sprintf(`{"password":%q,"token":%q}`, password, fresh)
			w := a.call(t, "POST", setupPath, body, 429)
			if w.Header().Get("Retry-After") == "" {
				t.Fatal("missing retry interval")
			}
			a.call(t, "POST", "/admin/api/login", body, 503)
			otherPeer := func(r *http.Request) { r.RemoteAddr = "198.51.100.4:33122" }
			a.call(t, "POST", setupPath, body, 204, otherPeer)
			if a.app.setupToken != "" {
				t.Fatal("spent setup token retained")
			}
		})
	}
}
