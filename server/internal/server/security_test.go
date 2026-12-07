package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"xpush/server/internal/config"
	"xpush/server/internal/store"
)

const adminBase = "/admin/api/"

func identityBody(password, code string) string {
	return fmt.Sprintf(`{"password":%q,"code":%q}`, password, code)
}
func asHost(host string) func(*http.Request) { return func(r *http.Request) { r.Host = host } }
func peer(i int) func(*http.Request) {
	return func(r *http.Request) { r.RemoteAddr = fmt.Sprintf("192.0.2.%d:443", i) }
}

func TestTOTPVectors(t *testing.T) {
	key := []byte("12345678901234567890")
	for _, tc := range []struct {
		unix int64
		code string
	}{{59, "287082"}, {1111111109, "081804"}, {1111111111, "050471"}, {1234567890, "005924"}, {2000000000, "279037"}, {20000000000, "353130"}} {
		if got := totpAt(key, tc.unix/30); got != tc.code {
			t.Fatalf("vector at %d", tc.unix)
		}
	}
	now := time.Unix(3000, 0)
	for offset := -2; offset <= 2; offset++ {
		step := now.Unix()/30 + int64(offset)
		code := totpAt(key, step)
		got, ok := matchStep(key, code, nil, now)
		if ok != (offset >= -1 && offset <= 1) || ok && got != step {
			t.Fatal(offset)
		}
		if ok {
			for _, last := range []int64{step, step + 1} {
				if _, ok := matchStep(key, code, &last, now); ok {
					t.Fatal("accepted stale code")
				}
			}
		}
	}
	for _, r := range "01ilo" {
		if codeMethod("aaaaaaaaa"+string(r)) != "totp" {
			t.Fatal("invalid alphabet")
		}
	}
}

type enrollment struct {
	Secret, URI string
	codes       []string
	code        string
}

func enroll(t *testing.T, a *adminClient) enrollment {
	t.Helper()
	result := decode[enrollment](t, a.call(t, "POST", adminBase+"totp/secret", "", 200).Body.Bytes())
	key, err := base32Secret.DecodeString(result.Secret)
	if err != nil || len(key) != 20 {
		t.Fatal("invalid secret")
	}
	uri, err := url.Parse(result.URI)
	if err != nil || uri.Path != "/XPush:push.example" || uri.Query().Get("secret") != result.Secret || uri.Query().Get("issuer") != "XPush" {
		t.Fatal("invalid key URI")
	}
	result.code = totpAt(key, time.Now().Unix()/30)
	body := fmt.Sprintf(`{"password":%q,"secret":%q,"code":%q}`, a.password, strings.ToLower(result.Secret), result.code)
	w := a.call(t, "POST", adminBase+"totp", body, 200)
	result.codes = decode[map[string][]string](t, w.Body.Bytes())["recovery_codes"]
	if len(result.codes) != 10 {
		t.Fatal("missing codes")
	}
	seen := map[string]bool{}
	valid := regexp.MustCompile("^[" + codeAlphabet + "]{5}-[" + codeAlphabet + "]{5}$")
	for _, code := range result.codes {
		if seen[code] || !valid.MatchString(code) {
			t.Fatal("invalid recovery codes")
		}
		seen[code] = true
	}
	return result
}
func TestTwoFactorLifecycle(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	other := *a
	other.cookie = nil
	other.signIn(t)
	result := enroll(t, a)
	other.call(t, "GET", adminBase+"security", "", 401)
	state := a.call(t, "GET", adminBase+"security", "", 200)
	if !strings.Contains(state.Body.String(), `"passkeys":[]`) || !strings.Contains(state.Body.String(), `"passkey_id":null`) {
		t.Fatal("security response")
	}
	errorCode(t, a.call(t, "POST", adminBase+"totp/secret", "", 409).Body.Bytes(), "totp_enabled")
	errorCode(t, a.call(t, "POST", adminBase+"totp", `{"password":"","secret":"","code":""}`, 409).Body.Bytes(), "totp_enabled")
	for _, path := range []string{"login", "totp/disable", "totp/recovery-codes", "passkeys/options"} {
		errorCode(t, a.call(t, "POST", adminBase+path, identityBody(a.password, " - - "), 401).Body.Bytes(), "code_required")
	}
	other.cookie = nil
	errorCode(t, other.call(t, "POST", adminBase+"login", identityBody(a.password, result.code), 401).Body.Bytes(), "bad_code")
	for i, code := range result.codes {
		body := identityBody(a.password, " "+strings.ToUpper(code)+"-")
		w := other.call(t, "POST", adminBase+"login", body, 200)
		if left := decode[map[string]int](t, w.Body.Bytes())["recovery_codes_left"]; left != 9-i {
			t.Fatalf("remaining %d", left)
		}
		if i == 0 {
			other.call(t, "POST", adminBase+"login", body, 401)
		}
	}
	secrets := append([]string{a.password, a.cookie.Value, result.code, result.Secret}, result.codes...)
	for _, secret := range secrets {
		if strings.Contains(a.logs.String(), secret) {
			t.Fatal("secret in log")
		}
	}
}

func TestFactorLimitsAndInput(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	for _, body := range []string{`{"passkey":{},"code":""}`, `{"password":"","passkey":null}`, `{"code":"123456"}`, `{"password":"","code":null}`, `{"passkey":{}}`, `{"passkey":null}`} {
		errorCode(t, a.call(t, "POST", adminBase+"login", body, 400).Body.Bytes(), "invalid_input")
	}
	secret := decode[enrollment](t, a.call(t, "POST", adminBase+"totp/secret", "", 200).Body.Bytes()).Secret
	activation := func(password, secret, code string) string {
		return fmt.Sprintf(`{"password":%q,"secret":%q,"code":%q}`, password, secret, code)
	}
	key, _ := base32Secret.DecodeString(secret)
	bad := "000000"
	if _, ok := matchStep(key, bad, nil, time.Now()); ok {
		bad = "999999"
	}
	a.call(t, "POST", adminBase+"totp", activation("", secret, bad), 401)
	for _, tc := range []struct{ secret, code, reason string }{{secret, "abc", "bad_code"}, {"invalid", bad, "invalid_secret"}, {secret, bad, "bad_code"}} {
		errorCode(t, a.call(t, "POST", adminBase+"totp", activation(a.password, tc.secret, tc.code), 400).Body.Bytes(), tc.reason)
	}
	if len(a.app.login.global) != 1 || len(a.app.login.byIP["192.0.2.1"]) != 1 {
		t.Fatal("enrollment changed failure count")
	}
	result := enroll(t, a)
	// Four wrong codes and a missing code must not reset the IP lock.
	login := func(code string, status, ip int) *httptest.ResponseRecorder {
		return a.call(t, "POST", adminBase+"login", identityBody(a.password, code), status, peer(ip))
	}
	for range 4 {
		login("invalid", 401, 5)
	}
	login("", 401, 5)
	login("invalid", 401, 5)
	login(result.codes[0], 429, 5)
	for range 5 {
		login("", 401, 6)
	}
	login("", 429, 6)
	for i := 0; i < 5; i++ {
		login("invalid", 401, 10+i)
	}
	a.app.password.matches = func(string) bool { t.Fatal("password KDF called during global code lock"); return false }
	w := login(result.codes[1], 429, 40)
	if w.Header().Get("Retry-After") == "" || strings.Count(a.logs.String(), "admin_totp_locked") != 1 {
		t.Fatal("global code lock")
	}
}

func TestFactorSensitiveChangesAndSetup(t *testing.T) {
	a := &adminClient{fixture: setup(t, 120), password: token()}
	a.cookie = a.call(t, "POST", setupPath, fmt.Sprintf(`{"password":%q,"token":%q}`, a.password, a.app.setupToken), 204).Result().Cookies()[0]
	result := enroll(t, a)
	// Viewing a token needs the second factor; a failed lookup must not consume it.
	created := decode[tokenResult](t, a.call(t, "POST", adminBase+"tokens", `{"name":"app"}`, 201).Body.Bytes())
	reveal := adminBase + "tokens/" + strconv.FormatInt(created.Item.ID, 10) + "/reveal"
	errorCode(t, a.call(t, "POST", reveal, fmt.Sprintf(`{"password":%q}`, a.password), 401).Body.Bytes(), "code_required")
	errorCode(t, a.call(t, "POST", adminBase+"tokens/999/reveal", identityBody(a.password, result.codes[9]), 404).Body.Bytes(), "not_found")
	if got := decode[struct{ Token string }](t, a.call(t, "POST", reveal, identityBody(a.password, result.codes[9]), 200).Body.Bytes()).Token; got != created.Token {
		t.Fatal("revealed a different token")
	}
	errorCode(t, a.call(t, "POST", reveal, identityBody(a.password, result.codes[9]), 401).Body.Bytes(), "bad_code")
	a.call(t, "POST", passwordPath, fmt.Sprintf(`{"current":%q,"new":%q}`, a.password, token()), 401)
	a.call(t, "POST", passwordPath, fmt.Sprintf(`{"current":%q,"new":"bad","code":%q}`, a.password, result.codes[0]), 400)
	a.call(t, "POST", adminBase+"passkeys/options", identityBody(a.password, result.codes[0]), 400, asHost("[::1]:8443"))
	w := a.call(t, "POST", adminBase+"totp/recovery-codes", identityBody(a.password, result.codes[0]), 200)
	codes := decode[map[string][]string](t, w.Body.Bytes())["recovery_codes"]
	if len(codes) != 10 {
		t.Fatal("replacement codes")
	}
	a.call(t, "POST", adminBase+"login", identityBody(a.password, result.codes[1]), 401)
	if _, err := a.app.db.ResetAdminPassword(t.Context()); err != nil {
		t.Fatal(err)
	}
	restarted, err := New(a.app.db, a.app.cfg, a.app.log)
	if err != nil {
		t.Fatal(err)
	}
	a.app = restarted
	a.password = token()
	w = a.call(t, "POST", setupPath, fmt.Sprintf(`{"password":%q,"token":%q}`, a.password, a.app.setupToken), 200)
	if !decode[map[string]bool](t, w.Body.Bytes())["login_required"] || len(w.Result().Cookies()) != 0 {
		t.Fatal("setup bypassed 2FA")
	}
	a.call(t, "GET", adminBase+"session", "", 401)
	a.cookie = a.call(t, "POST", adminBase+"login", identityBody(a.password, codes[0]), 200).Result().Cookies()[0]
	a.call(t, "POST", adminBase+"totp/disable", identityBody(a.password, codes[1]), 204)
	errorCode(t, a.call(t, "POST", adminBase+"totp/disable", identityBody(a.password, ""), 409).Body.Bytes(), "totp_disabled")
	a.signIn(t)
}

func TestTOTPLoginAndLiveReset(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	e := enroll(t, a)
	key, _ := base32Secret.DecodeString(e.Secret)
	w := a.call(t, "POST", adminBase+"login", identityBody(a.password, totpAt(key, time.Now().Unix()/30+1)), 204)
	a.cookie = w.Result().Cookies()[0]
	if !strings.Contains(a.call(t, "GET", adminBase+"security", "", 200).Body.String(), `"method":"totp"`) {
		t.Fatal("wrong method")
	}
	err := a.app.db.AdminTransaction(t.Context(), func(tx *store.AdminTx) error {
		return tx.AddPasskey(&store.Passkey{CredentialID: []byte{1}, PublicKey: []byte{2}, RPID: "other.example"})
	})
	if err != nil {
		t.Fatal(err)
	}
	enabled, keys, err := a.app.db.ResetAdmin2FA(t.Context())
	if err != nil || !enabled || keys != 1 {
		t.Fatal(enabled, keys, err)
	}
	a.call(t, "GET", adminBase+"security", "", 401)
	a.signIn(t)
	if !strings.Contains(a.call(t, "GET", adminBase+"security", "", 200).Body.String(), `"passkeys":[]`) {
		t.Fatal("passkeys survived reset")
	}
}

func TestLoginAudit(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	e := enroll(t, a)
	a.cookie = nil
	a.call(t, "POST", adminBase+"login", identityBody(a.password, ""), 401)
	a.call(t, "POST", adminBase+"login", identityBody(a.password, "not a code"), 401)
	a.call(t, "POST", adminBase+"login", identityBody(a.password, e.codes[0]), 200)
	a.call(t, "POST", adminBase+"login", "{}", 403, func(r *http.Request) { r.Header.Del("X-XPush-Admin") })
	type event struct {
		Msg, Method, Reason, IP string
		OK                      bool
	}
	var events []event
	for _, line := range strings.Split(strings.TrimSpace(a.logs.String()), "\n") {
		var entry event
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Msg == "admin_login" {
			events = append(events, entry)
		}
	}
	if len(events) != 5 {
		t.Fatal("login audit count", len(events))
	}
	for i, want := range []struct{ method, reason string }{{"password", ""}, {"totp", "code_required"}, {"totp", "bad_code"}, {"recovery_code", ""}, {"password", "bad_origin"}} {
		got := events[i]
		if got.Method != want.method || got.Reason != want.reason || got.OK != (want.reason == "") || got.IP == "" {
			t.Fatal("audit entry", i, got)
		}
	}
}

func TestPasswordVerificationReleasesDatabaseAndRechecksSession(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	e := enroll(t, a)
	original := a.app.password.matches
	a.app.password.matches = func(password string) bool {
		// A revocation on the same single-connection pool must finish during verification.
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := a.app.db.EndSession(ctx, config.Digest(a.cookie.Value)); err != nil {
			t.Fatalf("database unavailable during password verification: %v", err)
		}
		return original(password)
	}
	w := a.call(t, "POST", adminBase+"totp/disable", identityBody(a.password, e.codes[0]), 401)
	errorCode(t, w.Body.Bytes(), "unauthorized")
	a.app.password.matches = original
	w = a.call(t, "POST", adminBase+"login", identityBody(a.password, e.codes[0]), 200)
	if left := decode[map[string]int](t, w.Body.Bytes())["recovery_codes_left"]; left != 9 {
		t.Fatal("revoked session changed recovery codes", left)
	}
}

func TestPasswordLoginReadsFactorStateAfterVerification(t *testing.T) {
	a := newAdmin(t)
	original := a.app.password.matches
	a.app.password.matches = func(password string) bool {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := a.app.db.AdminTransaction(ctx, func(tx *store.AdminTx) error {
			return tx.EnableTOTP(base32Secret.EncodeToString([]byte(token())[:20]), 0, nil, "", time.Now().UnixMilli())
		})
		if err != nil {
			t.Fatalf("database unavailable during password verification: %v", err)
		}
		return original(password)
	}
	w := a.call(t, "POST", adminBase+"login", identityBody(a.password, ""), 401)
	errorCode(t, w.Body.Bytes(), "code_required")
	if len(w.Result().Cookies()) != 0 {
		t.Fatal("issued session after factor state changed")
	}
}
