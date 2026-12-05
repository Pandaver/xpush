package server

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"xpush/server/internal/config"
	"xpush/server/internal/store"
)

const ipWindow = 15 * time.Minute

type loginLimiter struct {
	mu sync.RWMutex
	attempts
	missing  attempts
	badCodes []time.Time
}

type attempts struct {
	byIP   map[string][]time.Time
	global []time.Time
}

func (s *Server) clientIP(r *http.Request) string {
	if h := r.Header.Values("X-Real-IP"); s.cfg.Mode == config.ModeProxy && len(h) == 1 {
		if ip, err := netip.ParseAddr(h[0]); err == nil {
			return ip.Unmap().String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Unmap().String()
	}
	return host
}

func (l *loginLimiter) cleanup(now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.attempts.cleanup(now)
	l.missing.cleanup(now)
}

func (l *attempts) cleanup(now time.Time) {
	for ip, h := range l.byIP {
		if !h[len(h)-1].After(now.Add(-ipWindow)) {
			delete(l.byIP, ip)
		}
	}
}

// The caller holds mu through verification and any password or session update.
func (l *loginLimiter) verifyLocked(ip string, check func() bool, log *slog.Logger) (bool, time.Duration) {
	if wait := l.attempts.wait(ip, time.Now()); wait > 0 {
		return false, wait
	}
	if check() {
		delete(l.byIP, ip)
		return true, 0
	}
	l.attempts.fail(ip, time.Now(), log)
	return false, 0
}

func (l *attempts) wait(ip string, now time.Time) time.Duration {
	l.global = recentTimes(l.global, now.Add(-time.Minute))
	h := l.byIP[ip]
	var until time.Time
	if len(l.global) >= 20 {
		until = l.global[0].Add(time.Minute)
	}
	if len(h) >= 5 && h[len(h)-1].Add(ipWindow).After(until) {
		until = h[len(h)-1].Add(ipWindow)
	}
	return max(0, until.Sub(now))
}

func (l *attempts) fail(ip string, now time.Time, log *slog.Logger) {
	h := l.byIP[ip]

	l.global = append(recentTimes(l.global, now.Add(-time.Minute)), now)
	if len(l.global) == 20 {
		log.Warn("admin_login_locked", "scope", "global")
	}
	if l.byIP == nil {
		l.byIP = make(map[string][]time.Time)
	}
	if len(h) == 0 && len(l.byIP) >= 10000 {
		var oldest string
		var at time.Time
		for key, times := range l.byIP {
			last := times[len(times)-1]
			if at.IsZero() || last.Before(at) {
				oldest, at = key, last
			}
		}
		delete(l.byIP, oldest)
	}
	h = append(recentTimes(h, now.Add(-ipWindow)), now)
	l.byIP[ip] = h
	if len(h) == 5 {
		log.Warn("admin_login_locked", "scope", "ip")
	}
}

func cookieHash(r *http.Request) string {
	c, err := r.Cookie("xpush_admin")
	if err != nil {
		return ""
	}
	return config.Digest(c.Value)
}

func adminCookie(w http.ResponseWriter, value string, age int) {
	http.SetCookie(w, &http.Cookie{Name: "xpush_admin", Value: value, Path: "/admin", HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode, MaxAge: age})
}

func allowLoginAttempt(w http.ResponseWriter, wait time.Duration) bool {
	if wait > 0 {
		seconds := int((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		reply(w, 429, map[string]any{"error": "too_many_attempts", "retry_after": seconds})
		return false
	}
	return true
}

func (s *Server) newAdminSession(r *http.Request, tag string) (string, store.AdminSession) {
	var secret [32]byte
	rand.Read(secret[:])
	value := base64.RawURLEncoding.EncodeToString(secret[:])
	agent := r.UserAgent()
	if len(agent) > 256 {
		agent = agent[:256]
		for len(agent) > 0 && !utf8.ValidString(agent) {
			agent = agent[:len(agent)-1]
		}
	}
	return value, store.AdminSession{Hash: config.Digest(value), OldHash: cookieHash(r), IP: s.clientIP(r), Agent: agent, Tag: tag, Created: time.Now()}
}

func sessionCreated(w http.ResponseWriter, value string) {
	adminCookie(w, value, int(store.SessionLifetime/time.Second))
	w.WriteHeader(204)
}

func (s *Server) setupAllowed(w http.ResponseWriter, password adminPassword) bool {
	if password.source != "" {
		fail(w, 409, "already_set")
		return false
	}
	if !time.Now().Before(s.started.Add(SetupWindow)) {
		fail(w, 403, "setup_expired")
		return false
	}
	return true
}

func (s *Server) setupAdmin(w http.ResponseWriter, r *http.Request, snapshot adminPassword) {
	if !s.setupAllowed(w, snapshot) {
		return
	}
	var body struct {
		Password *string `json:"password"`
		Token    string  `json:"token"`
	}
	if !adminJSON(w, r, &body) {
		return
	}
	if body.Password == nil {
		fail(w, 400, "invalid_input")
		return
	}
	s.login.mu.Lock()
	defer s.login.mu.Unlock()
	if !s.setupAllowed(w, s.password) {
		return
	}
	ok, wait := s.login.verifyLocked(s.clientIP(r), func() bool {
		return s.setupToken != "" && subtle.ConstantTimeCompare([]byte(body.Token), []byte(s.setupToken)) == 1
	}, s.log)
	if !allowLoginAttempt(w, wait) {
		return
	}
	if !ok {
		fail(w, 403, "bad_setup_token")
		return
	}
	if !validPassword(*body.Password) {
		fail(w, 400, "invalid_password")
		return
	}
	next, encoded, err := newPassword(*body.Password)
	if err != nil {
		fail(w, 500, "password_hash_failed")
		return
	}
	if !s.setupAllowed(w, s.password) {
		return
	}
	value, session := s.newAdminSession(r, next.tag)
	var loginRequired bool
	err = s.db.AdminTransaction(r.Context(), func(tx *store.AdminTx) error {
		state, err := tx.TOTP()
		if err != nil {
			return err
		}
		loginRequired = state.Secret != nil
		if loginRequired {
			return tx.SetPassword(encoded, true, nil)
		}
		return tx.SetPassword(encoded, true, &session)
	})
	if errors.Is(err, store.ErrPasswordSet) {
		fail(w, 409, "already_set")
		return
	}
	if err != nil {
		s.dbError(w, err)
		return
	}
	s.password = next
	s.setupToken = ""
	s.log.Info("admin_setup", "ip", session.IP)
	if loginRequired {
		reply(w, 200, map[string]bool{"login_required": true})
		return
	}
	sessionCreated(w, value)
}

func validPassword(password string) bool {
	return len(password) <= 1024 && utf8.RuneCountInString(password) >= 10
}

func newPassword(password string) (adminPassword, string, error) {
	encoded, err := config.GeneratePasswordHash(password)
	if err != nil {
		return adminPassword{}, "", err
	}
	next, err := parseAdminPassword(encoded, "database")
	return next, encoded, err
}

func (s *Server) logoutAdmin(w http.ResponseWriter, r *http.Request) {
	if hash := cookieHash(r); hash != "" {
		if err := s.db.EndSession(r.Context(), hash); err != nil {
			s.dbError(w, err)
			return
		}
	}
	adminCookie(w, "", -1)
	s.log.Info("admin_logout")
	w.WriteHeader(204)
}
