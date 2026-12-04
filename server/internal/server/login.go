package server

import (
	"crypto/rand"
	"encoding/base64"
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
	mu     sync.Mutex
	byIP   map[string][]time.Time
	global []time.Time
}

func clientIP(r *http.Request) string {
	if h := r.Header.Values("X-Real-IP"); len(h) == 1 {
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
	for ip, h := range l.byIP {
		if !h[len(h)-1].After(now.Add(-ipWindow)) {
			delete(l.byIP, ip)
		}
	}
}

func (l *loginLimiter) verify(ip string, check func() bool, log *slog.Logger) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.global = recentTimes(l.global, now.Add(-time.Minute))
	h := l.byIP[ip]
	var until time.Time
	if len(l.global) >= 20 {
		until = l.global[0].Add(time.Minute)
	}
	if len(h) >= 5 && h[len(h)-1].Add(ipWindow).After(until) {
		until = h[len(h)-1].Add(ipWindow)
	}
	if until.After(now) {
		return false, until.Sub(now)
	}
	if check() {
		delete(l.byIP, ip)
		return true, 0
	}
	now = time.Now()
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
	return false, 0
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

func (s *Server) loginAdmin(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Password *string `json:"password"`
	}
	if !adminJSON(w, r, &body) {
		return
	}
	if body.Password == nil {
		fail(w, 400, "invalid_input")
		return
	}
	ip := clientIP(r)
	ok, wait := s.login.verify(ip, func() bool { return *body.Password != "" && s.password.Matches(*body.Password) }, s.log)
	if wait > 0 {
		seconds := int((wait + time.Second - 1) / time.Second)
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		reply(w, 429, map[string]any{"error": "too_many_attempts", "retry_after": seconds})
		return
	}
	if !ok {
		s.log.Info("admin_login", "ip", ip, "ok", false)
		fail(w, 401, "bad_password")
		return
	}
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
	if err := s.db.StartSession(r.Context(), config.Digest(value), cookieHash(r), ip, agent, s.pwTag, time.Now()); err != nil {
		s.dbError(w, err)
		return
	}
	s.log.Info("admin_login", "ip", ip, "ok", true)
	adminCookie(w, value, int(store.SessionLifetime/time.Second))
	w.WriteHeader(204)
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
