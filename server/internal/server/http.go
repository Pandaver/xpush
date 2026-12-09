package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"xpush/server/internal/config"
	"xpush/server/internal/fcm"
	"xpush/server/internal/protocol"
	"xpush/server/internal/store"
)

const Version = "0.14.0"
const SetupWindow = 30 * time.Minute

type adminPassword struct {
	matches     func(string) bool
	tag, source string
}

func parseAdminPassword(encoded, source string) (adminPassword, error) {
	hash, err := config.ParsePasswordHash(encoded)
	if err != nil {
		return adminPassword{}, err
	}
	return adminPassword{matches: hash.Matches, tag: config.Digest(encoded)[:16], source: source}, nil
}

type Server struct {
	// deliverIdle, when set (tests only), is called each time a delivery loop has
	// found nothing to send and starts waiting for a wake.
	deliverIdle func(device string)
	db          *store.Store
	log         *slog.Logger
	cfg         config.Config
	started     time.Time
	setupToken  string        // Protected by login.mu.
	password    adminPassword // Protected by login.mu.
	authMu      sync.RWMutex
	auth        store.Credentials
	limitsMu    sync.Mutex
	hits        map[int64][]time.Time
	login       loginLimiter
	challenges  challengeStore
	template    moduleCache
	links       packageLinks
	slotsMu     sync.Mutex
	slots       map[string]*slot
	wsHandlers  sync.WaitGroup

	dialContext func(context.Context, string, string) (net.Conn, error)
	rootPool    func() (*x509.CertPool, error)
	accessCache accessCache
	updates     updateChecker
	fcm         *fcm.Manager
}

func New(db *store.Store, c config.Config, log *slog.Logger) (*Server, error) {
	s := &Server{db: db, log: log, started: time.Now(), hits: map[int64][]time.Time{}, slots: map[string]*slot{}}
	rand.Read(s.challenges.key[:])
	s.challenges.used = make(map[string]int64)
	s.dialContext = (&net.Dialer{}).DialContext
	s.rootPool = x509.SystemCertPool
	s.updates.url = githubReleasesURL
	s.updates.client = &http.Client{
		Timeout:       10 * time.Second,
		Transport:     http.DefaultTransport.(*http.Transport).Clone(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	ctx := context.Background()
	encoded, source := c.AdminPasswordHash, "config"
	var err error
	if encoded == "" {
		encoded, err = db.AdminPasswordHash(ctx)
		source = "database"
	}
	if err == nil {
		s.password, err = parseAdminPassword(encoded, source)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err := db.Import(ctx, c, log); err != nil {
		return nil, err
	}
	c.API, c.Devices = nil, nil
	if c.Mode == "" {
		c.Mode = config.ModeDirect
	}
	s.cfg = c
	db.SetFCMKey(c.FCMKey)
	s.fcm = fcm.NewManager(db, fcm.Config{ClientID: "android-31", NetworkType: 1}, log, s.wakeDevice)
	s.fcm.OnState = func(device string) { s.pushFCMStatus(device, false) }
	if err := s.reload(); err != nil {
		return nil, err
	}
	if len(s.auth.API) == 0 || len(s.auth.Devices) == 0 {
		log.Warn("missing_credentials", "api_tokens", len(s.auth.API), "devices", len(s.auth.Devices))
	}
	if s.password.source == "" {
		raw := rand.Text()
		s.setupToken = strings.Join([]string{raw[:5], raw[5:10], raw[10:15], raw[15:20]}, "-")
		log.Info("setup_token", "token", s.setupToken, "hint", "请在管理后台首次设置时输入此口令。")
		log.Warn("admin_setup_open", "deadline", s.started.Add(SetupWindow).UTC().Format(time.RFC3339Nano))
	}
	return s, nil
}

// Call under authMu after a committed mutation, even if the request was canceled.
func (s *Server) reload() error {
	auth, err := s.db.Credentials(context.Background(), time.Now().UnixMilli())
	if err != nil {
		s.auth = store.Credentials{}
		return err
	}
	s.auth = auth
	return nil
}

func (s *Server) slot(id string, create bool) *slot {
	s.slotsMu.Lock()
	defer s.slotsMu.Unlock()
	if create && s.slots[id] == nil {
		s.slots[id] = &slot{sessions: make(map[*session]bool)}
	}
	return s.slots[id]
}

func recentTimes(times []time.Time, cutoff time.Time) []time.Time {
	for len(times) > 0 && !times[0].After(cutoff) {
		times = times[1:]
	}
	return times
}

func (s *Server) allow(id int64, now time.Time) bool {
	s.limitsMu.Lock()
	defer s.limitsMu.Unlock()
	h := recentTimes(s.hits[id], now.Add(-time.Minute))
	if len(h) >= s.cfg.RateLimit {
		return false
	}
	s.hits[id] = append(h, now)
	return true
}

func bearerHash(r *http.Request) string {
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 {
		return ""
	}
	scheme, token, ok := strings.Cut(headers[0], " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return ""
	}
	return config.Digest(token)
}

func (s *Server) authenticate(w http.ResponseWriter, r *http.Request, hash string) (store.TokenAuth, bool) {
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	a, ok := s.auth.API[hash]
	now := time.Now()
	if !ok || (a.ExpiresAt != nil && *a.ExpiresAt <= now.UnixMilli()) {
		fail(w, 401, "unauthorized")
		return a, false
	}
	if !s.allow(a.ID, now) {
		fail(w, 429, "rate_limited")
		return a, false
	}
	if err := s.db.UseToken(r.Context(), a.ID, now.UnixMilli()); err != nil {
		s.dbError(w, err)
		return a, false
	}
	return a, true
}

func reply(w http.ResponseWriter, status int, v any) {
	if audit, ok := w.(*loginAudit); ok && status >= 400 {
		switch data := v.(type) {
		case map[string]string:
			audit.reason = data["error"]
		case map[string]any:
			audit.reason, _ = data["error"].(string)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, reason string) {
	reply(w, status, map[string]string{"error": reason})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == moduleManifestPath || path == moduleZIPPath || path == moduleChangelogPath {
		s.publicModule(w, r)
		return
	}
	if path == "/pkg" || strings.HasPrefix(path, "/pkg/") {
		s.downloadPackage(w, r)
		return
	}
	if path == "/" {
		if methodAllowed(w, r.Method, "GET, HEAD") {
			http.Redirect(w, r, "/admin/", http.StatusFound)
		}
		return
	}
	if path == "/admin" || strings.HasPrefix(path, "/admin/") {
		s.admin(w, r)
		return
	}
	hash := bearerHash(r)
	var auth store.TokenAuth
	if path == "/api" || strings.HasPrefix(path, "/api/") {
		var ok bool
		auth, ok = s.authenticate(w, r, hash)
		if !ok {
			return
		}
	}
	var method string
	switch {
	case path == "/healthz", path == "/api/devices", path == "/api/stats", path == "/ws":
		method = http.MethodGet
	case path == "/api/send", path == "/api/cancel":
		method = http.MethodPost
	case strings.HasPrefix(path, "/api/icons/"):
		method = http.MethodPut
	default:
		fail(w, 404, "not_found")
		return
	}
	if r.Method != method {
		w.Header().Set("Allow", method)
		fail(w, 405, "method_not_allowed")
		return
	}
	if len(auth.Packages) > 0 && path != "/api/send" && path != "/api/cancel" {
		fail(w, 403, "token_restricted")
		return
	}
	switch path {
	case "/healthz":
		if s.db.Ping(r.Context()) != nil {
			fail(w, 503, "database_unavailable")
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	case "/ws":
		s.websocket(w, r, hash)
	case "/api/send", "/api/cancel":
		s.enqueue(w, r, path == "/api/cancel", auth)
	case "/api/stats":
		stats, err := s.db.Stats(r.Context(), time.Now())
		if err != nil {
			s.dbError(w, err)
			return
		}
		reply(w, 200, stats)
	case "/api/devices":
		devices, err := s.deviceList(r.Context(), true, "", time.Now())
		if err != nil {
			s.dbError(w, err)
			return
		}
		statuses := make([]store.DeviceStatus, 0, len(devices))
		for _, d := range devices {
			statuses = append(statuses, d.DeviceStatus)
		}
		reply(w, 200, map[string]any{"devices": statuses})
	default:
		s.putIcon(w, r, strings.TrimPrefix(path, "/api/icons/"))
	}
}

func (s *Server) dbError(w http.ResponseWriter, err error) {
	s.log.Error("database_error", "error", err)
	fail(w, 500, "database_error")
}

// WaitConnections is called after HTTP shutdown cancels the hijacked connections.
func (s *Server) WaitConnections() { s.wsHandlers.Wait() }

var iconName = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)
var packageName = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z0-9_]+)+$`)
var shaPattern = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)

func validIconName(name string) bool {
	return name != "." && name != ".." && iconName.MatchString(name)
}

func readBody(w http.ResponseWriter, r *http.Request, max int64) ([]byte, bool) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			fail(w, 413, "too_large")
		} else {
			fail(w, 400, "invalid_body")
		}
		return nil, false
	}
	return data, true
}

func (s *Server) putIcon(w http.ResponseWriter, r *http.Request, name string) {
	if !validIconName(name) {
		fail(w, 400, "invalid_icon_name")
		return
	}
	data, ok := readBody(w, r, 64<<10)
	if !ok {
		return
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width > 512 || cfg.Height > 512 {
		fail(w, 400, "invalid_png")
		return
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		fail(w, 400, "invalid_png")
		return
	}
	sha, err := s.db.PutIcon(r.Context(), name, data)
	if err != nil {
		s.dbError(w, err)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/admin/") {
		s.log.Info("admin_icon_uploaded", "name", name, "sha", sha)
	}
	reply(w, 200, map[string]string{"sha": sha})
}

type input struct {
	ID         *string `json:"id"`
	To         *string `json:"to"`
	Title      string  `json:"title"`
	Body       string  `json:"body"`
	Link       string  `json:"link"`
	Icon       string  `json:"icon"`
	SmallIcon  string  `json:"small_icon"`
	Channel    string  `json:"channel"`
	Importance string  `json:"importance"`
	CollapseID *string `json:"collapse_id"`
	UserID     int     `json:"user_id"`
	TTL        *int64  `json:"ttl"`
	Device     string  `json:"device"`
}

func multipartFields(data []byte, boundary string) (url.Values, error) {
	reader := multipart.NewReader(bytes.NewReader(data), boundary)
	fields := url.Values{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			return fields, nil
		}
		if err != nil {
			return nil, err
		}
		if part.FileName() != "" || part.FormName() == "" {
			return nil, errors.New("expected a text form field")
		}
		value, err := io.ReadAll(part)
		if err != nil {
			return nil, err
		}
		fields.Add(part.FormName(), string(value))
	}
}

func parseInput(w http.ResponseWriter, r *http.Request) (input, bool) {
	var in input
	data, ok := readBody(w, r, 128<<10)
	if !ok {
		return in, false
	}
	kind, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	switch kind {
	case "application/x-www-form-urlencoded", "multipart/form-data":
		var fields url.Values
		var err error
		if kind == "multipart/form-data" {
			fields, err = multipartFields(data, params["boundary"])
		} else {
			fields, err = url.ParseQuery(string(data))
		}
		if err != nil {
			fail(w, 400, "invalid_form")
			return in, false
		}
		obj := map[string]any{}
		for k, v := range fields {
			if len(v) != 1 || !utf8.ValidString(v[0]) {
				fail(w, 400, "invalid_form")
				return in, false
			}
			if k == "ttl" || k == "user_id" {
				n, err := strconv.ParseInt(v[0], 10, 64)
				if err != nil {
					fail(w, 400, "invalid_number")
					return in, false
				}
				obj[k] = n
			} else {
				obj[k] = v[0]
			}
		}
		data, _ = json.Marshal(obj)
	case "application/json":
	default:
		fail(w, 415, "unsupported_content_type")
		return in, false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if !utf8.Valid(data) || dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
		fail(w, 400, "invalid_input")
		return in, false
	}
	return in, true
}

func (in input) validate(cancel bool) string {
	if in.ID != nil {
		if !cancel {
			return "invalid_input"
		}
		if *in.ID == "" || in.To != nil || in.CollapseID != nil {
			return "invalid_cancel"
		}
		return ""
	}
	if cancel && in.To == nil && in.CollapseID == nil {
		return "invalid_cancel"
	}
	if in.To == nil || !packageName.MatchString(*in.To) {
		return "invalid_to"
	}
	if in.CollapseID != nil && utf8.RuneCountInString(*in.CollapseID) > 64 || cancel && (in.CollapseID == nil || *in.CollapseID == "") {
		return "invalid_collapse_id"
	}
	if in.UserID < 0 || int64(in.UserID) > math.MaxInt32 {
		return "invalid_user_id"
	}
	if cancel {
		return ""
	}
	if in.Title == "" || utf8.RuneCountInString(in.Title) > 256 {
		return "invalid_title"
	}
	if utf8.RuneCountInString(in.Body) > 4096 {
		return "invalid_body"
	}
	if utf8.RuneCountInString(in.Link) > 2048 {
		return "invalid_link"
	}
	if utf8.RuneCountInString(in.Channel) > 40 {
		return "invalid_channel"
	}
	if !slices.Contains([]string{"", "high", "default", "low"}, in.Importance) {
		return "invalid_importance"
	}
	for _, name := range []string{in.Icon, in.SmallIcon} {
		if name != "" && !validIconName(name) {
			return "invalid_icon_name"
		}
	}
	return ""
}

func (s *Server) enqueue(w http.ResponseWriter, r *http.Request, cancel bool, auth store.TokenAuth) {
	var in input
	var ok bool
	if strings.HasPrefix(r.URL.Path, "/admin/") {
		ok = adminJSON(w, r, &in)
	} else {
		in, ok = parseInput(w, r)
	}
	if !ok {
		return
	}
	if reason := in.validate(cancel); reason != "" {
		fail(w, 400, reason)
		return
	}
	if in.ID != nil {
		res, err := s.db.Recall(r.Context(), *in.ID, auth, time.Now(), s.cfg.QueueLimit)
		if errors.Is(err, sql.ErrNoRows) {
			fail(w, 404, "unknown_id")
			return
		}
		if err != nil {
			s.dbError(w, err)
			return
		}
		s.notifyEnqueued(res.Commands, "cancel")
		if auth.ID == 0 {
			s.log.Info("admin_cancel", "id", res.ID, "devices", len(res.Devices))
		}
		reply(w, 200, res)
		return
	}
	ts := time.Now().UnixMilli()
	ttl := int64(604800)
	m := protocol.Message{Op: "cancel", To: *in.To, UserID: in.UserID}
	if in.CollapseID != nil {
		m.CollapseID = *in.CollapseID
	}
	if !cancel {
		m.Op, m.Title, m.Body, m.Link = "post", in.Title, in.Body, in.Link
		m.Channel, m.Importance = in.Channel, in.Importance
		if m.Channel == "" {
			m.Channel = "推送"
		}
		if m.Importance == "" {
			m.Importance = "high"
		}
		if in.TTL != nil {
			ttl = *in.TTL
		}
	} else {
		in.Icon, in.SmallIcon = "", ""
	}
	if ttl < 0 || ttl > (math.MaxInt64-ts)/1000 {
		fail(w, 400, "invalid_ttl")
		return
	}
	if len(auth.Packages) > 0 && !slices.Contains(auth.Packages, m.To) {
		fail(w, 403, "package_not_allowed")
		return
	}
	res, err := s.db.Enqueue(r.Context(), in.Device, auth.ID, m, in.Icon, in.SmallIcon, ts, ts+ttl*1000, s.cfg.QueueLimit)
	if errors.Is(err, store.ErrUnknownDevice) {
		fail(w, 400, "unknown_device")
		return
	}
	if errors.Is(err, store.ErrNoDevices) {
		fail(w, 409, "no_devices")
		return
	}
	if errors.Is(err, store.ErrIcon) {
		fail(w, 400, "unknown_icon")
		return
	}
	if err != nil {
		s.dbError(w, err)
		return
	}
	s.notifyEnqueued(res, m.Op)
	if auth.ID == 0 {
		event := "admin_send"
		if cancel {
			event = "admin_cancel"
		}
		s.log.Info(event, "id", res.ID, "devices", len(res.Seqs))
	}
	reply(w, 200, res)
}

func (s *Server) notifyEnqueued(res store.Receipt, op string) {
	s.logDrops(res.Dropped)
	for id, seq := range res.Seqs {
		s.log.Info("enqueued", "device", id, "seq", seq, "id", res.ID, "op", op)
		if sl := s.slot(id, false); sl != nil {
			sl.notify()
		}
	}
}

func (s *Server) logDrops(drops []store.Drop) {
	for _, d := range drops {
		s.log.Info("dropped", "device", d.Device, "seq", d.Seq, "reason", d.Reason)
	}
}

func (s *Server) Cleanup(ctx context.Context) {
	now := time.Now()
	s.login.cleanup(now)
	s.links.cleanup(now)
	s.limitsMu.Lock()
	for id, h := range s.hits {
		if len(recentTimes(h, now.Add(-time.Minute))) == 0 {
			delete(s.hits, id)
		}
	}
	s.limitsMu.Unlock()
	s.login.mu.RLock()
	expired, err := s.db.Cleanup(ctx, now, s.password.tag)
	s.login.mu.RUnlock()
	if err != nil && !errors.Is(err, context.Canceled) {
		s.log.Error("cleanup_failed", "error", err)
		return
	}
	s.logDrops(expired)
	s.fcmCleanup(ctx)
}
