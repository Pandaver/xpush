package server

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"

	"xpush/server/internal/config"
	"xpush/server/internal/store"
)

type loginAudit struct {
	http.ResponseWriter
	method, reason string
}

type securityError struct {
	status int
	code   string
	wait   time.Duration
}

func (e *securityError) Error() string { return e.code }

func denied(status int, code string) error { return &securityError{status: status, code: code} }

func locked(wait time.Duration) error { return &securityError{429, "too_many_attempts", wait} }

// An omitted optional string is valid. An explicit JSON null is not.
type inputString struct {
	value   string
	present bool
}

func (v *inputString) UnmarshalJSON(raw []byte) error {
	if len(raw) == 0 || raw[0] != '"' {
		return errors.New("expected string")
	}
	v.present = true
	return json.Unmarshal(raw, &v.value)
}

const codeAlphabet = "abcdefghjkmnpqrstuvwxyz23456789"

var base32Secret = base32.StdEncoding.WithPadding(base32.NoPadding)

func normalizeCode(code string) string {
	// Only ASCII letters are case-insensitive in the recovery alphabet.
	return strings.Map(func(r rune) rune {
		switch {
		case r == ' ' || r == '-':
			return -1
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		default:
			return r
		}
	}, code)
}

func digits(code string) bool { return len(code) == 6 && strings.Trim(code, "0123456789") == "" }

func codeMethod(code string) string {
	if len(code) == 10 && strings.Trim(code, codeAlphabet) == "" {
		return "recovery_code"
	}
	return "totp"
}

func totpAt(key []byte, step int64) string {
	mac := hmac.New(sha1.New, key)
	mac.Write(binary.BigEndian.AppendUint64(nil, uint64(step)))
	hash := mac.Sum(nil)
	pos := hash[len(hash)-1] & 15
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(hash[pos:])&0x7fffffff)%1000000)
}

func matchStep(key []byte, code string, last *int64, now time.Time) (int64, bool) {
	current := now.Unix() / 30
	for step := current - 1; step <= current+1; step++ {
		if step >= 0 && (last == nil || step > *last) && subtle.ConstantTimeCompare([]byte(totpAt(key, step)), []byte(code)) == 1 {
			return step, true
		}
	}
	return 0, false
}

func newRecoveryCodes() (codes, hashes []string, err error) {
	seen := make(map[string]bool)
	limit := big.NewInt(int64(len(codeAlphabet)))
	for len(codes) < 10 {
		var b [10]byte
		for i := range b {
			index, err := rand.Int(rand.Reader, limit)
			if err != nil {
				return nil, nil, err
			}
			b[i] = codeAlphabet[index.Int64()]
		}
		code := string(b[:])
		if seen[code] {
			continue
		}
		seen[code] = true
		codes = append(codes, code[:5]+"-"+code[5:])
		hashes = append(hashes, config.Digest(code))
	}
	return
}

type identityInput struct{ Password, Code inputString }
type securityRequest struct {
	identityInput
	secret, newPassword, name string
	assertion                 *assertionInput
	registration              *registrationInput
}

func readSecurityRequest(w http.ResponseWriter, r *http.Request, rt adminRoute) (securityRequest, bool) {
	var req securityRequest
	switch rt.endpoint {
	case "login":
		var b struct {
			Password, Code inputString
			Passkey        json.RawMessage
		}
		if !adminJSON(w, r, &b) {
			return req, false
		}
		if b.Passkey != nil {
			if audit, ok := w.(*loginAudit); ok {
				audit.method = "passkey"
			}
			if b.Password.present || b.Code.present {
				break
			}
			var assertion assertionInput
			if !strictObject(b.Passkey, &assertion) || !assertion.complete() {
				break
			}
			req.assertion = &assertion
			return req, true
		}
		req.identityInput = identityInput{b.Password, b.Code}
	case "password":
		var b struct{ Current, New, Code inputString }
		if !adminJSON(w, r, &b) {
			return req, false
		}
		if !b.Current.present || !b.New.present {
			break
		}
		if !validPassword(b.New.value) {
			fail(w, 400, "invalid_password")
			return req, false
		}
		req.identityInput = identityInput{b.Current, b.Code}
		req.newPassword = b.New.value
	case "totp":
		var b struct{ Password, Secret, Code inputString }
		if !adminJSON(w, r, &b) {
			return req, false
		}
		if !b.Secret.present || !b.Code.present {
			break
		}
		req.identityInput = identityInput{b.Password, b.Code}
		req.secret = b.Secret.value
	case "totp/disable", "totp/recovery-codes", "passkeys/options", "tokens/reveal":
		if !adminJSON(w, r, &req.identityInput) {
			return req, false
		}
	case "passkeys":
		var b struct {
			Name       json.RawMessage
			Credential *registrationInput
		}
		if !adminJSON(w, r, &b) {
			return req, false
		}
		if b.Credential == nil || !b.Credential.complete() {
			break
		}
		name, ok := readName(b.Name, false)
		if !ok {
			fail(w, 400, "invalid_name")
			return req, false
		}
		req.name = *name
		req.registration = b.Credential
		return req, true
	case "passkey":
		if r.Method == "PATCH" {
			var b struct{ Name json.RawMessage }
			if !adminJSON(w, r, &b) {
				return req, false
			}
			name, ok := readName(b.Name, false)
			if !ok {
				fail(w, 400, "invalid_name")
				return req, false
			}
			req.name = *name
		}
		return req, true
	default:
		return req, true
	}
	if req.Password.present {
		return req, true
	}
	fail(w, 400, "invalid_input")
	return req, false
}

// Responses and in-memory success effects are published only after commit.
type securityCall struct {
	*Server
	*store.AdminTx
	r               *http.Request
	req             securityRequest
	ip, method      string
	status          int
	body            any
	cookie, event   string
	logFields       []any
	nextPassword    *adminPassword
	encodedPassword string
	enrollmentKey   []byte
	clearAttempts   bool
	usedChallenge   string
	challengeExpiry int64
}

func (s *Server) securityAPI(w http.ResponseWriter, r *http.Request, rt adminRoute, password adminPassword) {
	if rt.endpoint == "password" && password.source == "config" {
		fail(w, 409, "password_managed_by_config")
		return
	}
	req, ok := readSecurityRequest(w, r, rt)
	if !ok {
		return
	}
	s.login.mu.Lock()
	defer s.login.mu.Unlock()
	c := securityCall{Server: s, r: r, req: req, ip: s.clientIP(r), method: "password", status: 204}
	err := c.run(rt)
	if audit, ok := w.(*loginAudit); ok {
		audit.method = c.method
	}
	if err != nil {
		var problem *securityError
		if errors.As(err, &problem) {
			if problem.wait > 0 {
				allowLoginAttempt(w, problem.wait)
			} else {
				fail(w, problem.status, problem.code)
			}
		} else {
			s.adminError(w, err)
		}
		return
	}
	if c.usedChallenge != "" {
		s.challenges.consume(c.usedChallenge, c.challengeExpiry, s.challengeTime())
	}
	if c.clearAttempts {
		delete(s.login.byIP, c.ip)
		delete(s.login.missing.byIP, c.ip)
	}
	if c.nextPassword != nil {
		s.password = *c.nextPassword
	}
	if c.cookie != "" {
		adminCookie(w, c.cookie, int(store.SessionLifetime/time.Second))
	}
	if c.event != "" {
		s.log.Info(c.event, append([]any{"ip", c.ip}, c.logFields...)...)
	}
	if c.body != nil {
		reply(w, c.status, c.body)
	} else {
		w.WriteHeader(c.status)
	}
}

// The caller holds login.mu throughout. Cross-process resets can still change
// the database while the KDF runs, so the write transaction checks access again.
func (c *securityCall) run(rt adminRoute) error {
	ctx := c.r.Context()
	if c.req.Password.present {
		if rt.endpoint != "login" {
			if err := c.db.AdminTransaction(ctx, func(tx *store.AdminTx) error {
				_, err := c.checkAccess(tx, rt.endpoint)
				return err
			}); err != nil {
				return err
			}
		}
		if rt.endpoint == "totp" {
			key, err := c.enrollmentSecret()
			if err != nil {
				return err
			}
			c.enrollmentKey = key
		}
		if err := c.checkPassword(); err != nil {
			return err
		}
		if rt.endpoint == "password" {
			next, encoded, err := newPassword(c.req.newPassword)
			if err != nil {
				return denied(500, "password_hash_failed")
			}
			c.nextPassword = &next
			c.encodedPassword = encoded
		}
	}
	return c.db.AdminTransaction(ctx, func(tx *store.AdminTx) error {
		session, err := c.checkAccess(tx, rt.endpoint)
		if err != nil {
			return err
		}
		c.AdminTx = tx
		switch rt.endpoint {
		case "security":
			return c.securityInfo(session)
		case "login":
			if c.req.assertion != nil {
				return c.passkeyLogin()
			}
			return c.passwordLogin()
		case "password":
			return c.changePassword()
		case "passkeys/options", "passkeys", "passkey":
			return c.passkeyOperation(rt)
		case "tokens/reveal":
			return c.revealToken(rt.tokenID)
		default:
			return c.totpOperation(rt.endpoint)
		}
	})
}

func (c *securityCall) checkAccess(tx *store.AdminTx, endpoint string) (store.SessionInfo, error) {
	var session store.SessionInfo
	if endpoint == "login" {
		return session, nil
	}
	session, err := tx.Session(cookieHash(c.r), c.password.tag, time.Now())
	if errors.Is(err, sql.ErrNoRows) {
		return session, denied(401, "unauthorized")
	}
	if err != nil {
		return session, err
	}
	switch endpoint {
	case "passkeys/options":
		if rpID(c.r.Host) == "" {
			return session, denied(400, "passkey_needs_domain")
		}
	case "totp", "totp/secret", "totp/disable", "totp/recovery-codes":
	default:
		return session, nil
	}
	enabled, keys, err := tx.FactorStatus()
	if err != nil {
		return session, err
	}
	switch endpoint {
	case "passkeys/options":
		if keys >= maxPasskeys {
			return session, denied(409, "too_many_passkeys")
		}
	case "totp", "totp/secret":
		if enabled {
			return session, denied(409, "totp_enabled")
		}
	default:
		if !enabled {
			return session, denied(409, "totp_disabled")
		}
	}
	return session, nil
}

func (c *securityCall) securityInfo(session store.SessionInfo) error {
	state, err := c.TOTP()
	if err != nil {
		return err
	}
	keys, err := c.Passkeys()
	if err != nil {
		return err
	}
	var rp *string
	if id := rpID(c.r.Host); id != "" {
		rp = &id
	}
	c.status = 200
	c.body = map[string]any{
		"password_source": c.password.source,
		"totp":            map[string]any{"enabled": state.Secret != nil, "recovery_codes_left": state.Codes},
		"passkey_rp_id":   rp, "passkeys": keys, "session": session,
	}
	return nil
}

func (c *securityCall) passwordLogin() error {
	if err := c.verifySecondFactor(); err != nil {
		return err
	}
	value, session := c.newAdminSession(c.r, c.password.tag)
	session.Method = c.method
	c.cookie = value
	if err := c.StartSession(session); err != nil {
		return err
	}
	if c.method == "recovery_code" {
		state, err := c.TOTP()
		if err != nil {
			return err
		}
		c.status = 200
		c.body = map[string]int{"recovery_codes_left": state.Codes}
	}
	return nil
}

func (c *securityCall) changePassword() error {
	if err := c.verifySecondFactor(); err != nil {
		return err
	}
	value, session := c.newAdminSession(c.r, c.nextPassword.tag)
	if err := c.SetPassword(c.encodedPassword, false, &session); err != nil {
		return err
	}
	c.cookie = value
	c.event = "admin_password_changed"
	return nil
}

func (c *securityCall) checkLimits(now time.Time) error {
	wait := max(c.login.wait(c.ip, now), c.login.missing.wait(c.ip, now))
	if wait > 0 {
		return locked(wait)
	}
	return nil
}

func (c *securityCall) checkPassword() error {
	now := time.Now()
	if err := c.checkLimits(now); err != nil {
		return err
	}
	if code := normalizeCode(c.req.Code.value); code != "" {
		c.login.badCodes = recentTimes(c.login.badCodes, now.Add(-ipWindow))
		if len(c.login.badCodes) >= 10 {
			c.method = codeMethod(code)
			return locked(c.login.badCodes[0].Add(ipWindow).Sub(now))
		}
	}
	password := c.req.Password.value
	if password == "" || !c.password.matches(password) {
		c.login.fail(c.ip, time.Now(), c.log)
		return denied(401, "bad_password")
	}
	return nil
}

func (c *securityCall) verifySecondFactor() error {
	state, err := c.TOTP()
	if err != nil {
		return err
	}
	if state.Secret == nil {
		c.clearAttempts = true
		return nil
	}
	now := time.Now()
	code := normalizeCode(c.req.Code.value)
	c.method = codeMethod(code)
	if code == "" {
		c.login.missing.fail(c.ip, now, c.log)
		return denied(401, "code_required")
	}
	switch {
	case c.method == "recovery_code":
		err := c.ConsumeCode(config.Digest(code))
		if err == nil {
			c.clearAttempts = true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	case digits(code):
		key, err := base32Secret.DecodeString(*state.Secret)
		if err != nil {
			return errors.New("invalid stored TOTP secret")
		}
		if step, ok := matchStep(key, code, state.LastStep, now); ok {
			c.clearAttempts = true
			return c.SetStep(step)
		}
	}
	c.login.fail(c.ip, now, c.log)
	c.login.badCodes = append(c.login.badCodes, now)
	if len(c.login.badCodes) == 10 {
		c.log.Warn("admin_totp_locked")
	}
	return denied(401, "bad_code")
}

func (c *securityCall) totpOperation(endpoint string) error {
	if endpoint == "totp/secret" {
		var key [20]byte
		rand.Read(key[:])
		secret := base32Secret.EncodeToString(key[:])
		query := url.Values{"secret": {secret}, "issuer": {"XPush"}, "algorithm": {"SHA1"}, "digits": {"6"}, "period": {"30"}}
		label := url.PathEscape("XPush:" + hostname(c.r.Host))
		c.status = 200
		c.body = map[string]string{"secret": secret, "uri": "otpauth://totp/" + strings.ReplaceAll(label, ":", "%3A") + "?" + query.Encode()}
		return nil
	}
	if endpoint == "totp" {
		return c.enableTOTP()
	}
	if err := c.verifySecondFactor(); err != nil {
		return err
	}
	if endpoint == "totp/disable" {
		c.event = "admin_totp_disabled"
		return c.DisableTOTP()
	}
	codes, hashes, err := newRecoveryCodes()
	if err != nil {
		return err
	}
	c.event = "admin_recovery_codes_regenerated"
	c.status = 200
	c.body = map[string]any{"recovery_codes": codes}
	return c.ReplaceCodes(hashes, time.Now().UnixMilli())
}

// revealToken returns a stored API token after the caller proves again who they
// are, so a session left open in a browser is not enough to read every token.
func (c *securityCall) revealToken(id int64) error {
	if err := c.verifySecondFactor(); err != nil {
		return err
	}
	secret, err := c.TokenSecret(id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return denied(404, "not_found")
	case errors.Is(err, store.ErrRevoked):
		return denied(409, "revoked")
	case errors.Is(err, store.ErrNoSecret):
		return denied(409, "token_not_viewable")
	case err != nil:
		return err
	}
	c.status = 200
	c.body = map[string]string{"token": secret}
	c.event = "admin_token_revealed"
	c.logFields = []any{"id", id}
	return nil
}

func (c *securityCall) enrollmentSecret() ([]byte, error) {
	if len(c.req.secret) != 32 || strings.Trim(c.req.secret, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz234567") != "" {
		return nil, denied(400, "invalid_secret")
	}
	secret := strings.ToUpper(c.req.secret)
	key, err := base32Secret.DecodeString(secret)
	if err != nil {
		return nil, denied(400, "invalid_secret")
	}
	code := normalizeCode(c.req.Code.value)
	if !digits(code) {
		return nil, denied(400, "bad_code")
	}
	return key, nil
}

func (c *securityCall) enableTOTP() error {
	step, ok := matchStep(c.enrollmentKey, normalizeCode(c.req.Code.value), nil, time.Now())
	if !ok {
		return denied(400, "bad_code")
	}
	codes, hashes, err := newRecoveryCodes()
	if err != nil {
		return err
	}
	if err = c.EnableTOTP(base32Secret.EncodeToString(c.enrollmentKey), step, hashes, cookieHash(c.r), time.Now().UnixMilli()); err != nil {
		return err
	}
	c.clearAttempts = true
	c.event = "admin_totp_enabled"
	c.status = 200
	c.body = map[string]any{"recovery_codes": codes}
	return nil
}
