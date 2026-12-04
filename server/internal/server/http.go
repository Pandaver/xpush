package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"io"
	"log/slog"
	"math"
	"mime"
	"mime/multipart"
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
	"xpush/server/internal/protocol"
	"xpush/server/internal/store"
)

type Server struct {
	db           *store.Store
	log          *slog.Logger
	cfg          config.Config
	api, devices config.Auth
	limitsMu     sync.Mutex
	hits         map[string][]time.Time
	slots        map[string]*slot
	wsHandlers   sync.WaitGroup
}

func New(db *store.Store, c config.Config, log *slog.Logger) *Server {
	s := &Server{db: db, cfg: c, log: log, hits: map[string][]time.Time{}, slots: map[string]*slot{}}
	for _, a := range c.API {
		s.api.Add(a.Name, a.Token)
	}
	for _, d := range c.Devices {
		s.devices.Add(d.ID, d.Token)
		s.slots[d.ID] = &slot{}
	}
	return s
}

func (s *Server) allow(name string, now time.Time) bool {
	s.limitsMu.Lock()
	defer s.limitsMu.Unlock()
	h := s.hits[name]
	cutoff := now.Add(-time.Minute)
	i := 0
	for i < len(h) && !h[i].After(cutoff) {
		i++
	}
	h = h[i:]
	if len(h) >= s.cfg.RateLimit {
		return false
	}
	s.hits[name] = append(h, now)
	return true
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, reason string) {
	reply(w, status, map[string]string{"error": reason})
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	header := r.Header.Get("Authorization")
	if len(r.Header.Values("Authorization")) != 1 {
		header = ""
	}
	if path == "/api" || strings.HasPrefix(path, "/api/") {
		name := s.api.Match(header)
		if name == "" {
			fail(w, 401, "unauthorized")
			return
		}
		if !s.allow(name, time.Now()) {
			fail(w, 429, "rate_limited")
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
	switch path {
	case "/healthz":
		if s.db.Ping(r.Context()) != nil {
			fail(w, 503, "database_unavailable")
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	case "/ws":
		id := s.devices.Match(header)
		if id == "" {
			fail(w, 401, "unauthorized")
			return
		}
		s.websocket(w, r, id)
	case "/api/send", "/api/cancel":
		s.enqueue(w, r, path == "/api/cancel")
	case "/api/stats":
		stats, err := s.db.Stats(r.Context(), time.Now())
		if err != nil {
			s.dbError(w, err)
			return
		}
		reply(w, 200, stats)
	case "/api/devices":
		statuses := make([]store.DeviceStatus, 0, len(s.cfg.Devices))
		now := time.Now()
		for _, d := range s.cfg.Devices {
			status, err := s.db.Device(r.Context(), d.ID, now)
			if err != nil {
				s.dbError(w, err)
				return
			}
			status.ConnectedSince = s.slots[d.ID].since()
			status.Online = status.ConnectedSince != nil
			statuses = append(statuses, status)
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
	if !iconName.MatchString(name) {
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
	reply(w, 200, map[string]string{"sha": sha})
}

type input struct {
	To         string `json:"to"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	Link       string `json:"link"`
	Icon       string `json:"icon"`
	SmallIcon  string `json:"small_icon"`
	Channel    string `json:"channel"`
	Importance string `json:"importance"`
	CollapseID string `json:"collapse_id"`
	UserID     int    `json:"user_id"`
	TTL        *int64 `json:"ttl"`
	Device     string `json:"device"`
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
	if !packageName.MatchString(in.To) {
		return "invalid_to"
	}
	if utf8.RuneCountInString(in.CollapseID) > 64 || (cancel && in.CollapseID == "") {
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
		if name != "" && !iconName.MatchString(name) {
			return "invalid_icon_name"
		}
	}
	return ""
}

func (s *Server) enqueue(w http.ResponseWriter, r *http.Request, cancel bool) {
	in, ok := parseInput(w, r)
	if !ok {
		return
	}
	if reason := in.validate(cancel); reason != "" {
		fail(w, 400, reason)
		return
	}
	ts := time.Now().UnixMilli()
	ttl := int64(604800)
	m := protocol.Message{Op: "cancel", To: in.To, CollapseID: in.CollapseID, UserID: in.UserID}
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
	var targets []string
	if in.Device != "" {
		if s.slots[in.Device] == nil {
			fail(w, 400, "unknown_device")
			return
		}
		targets = []string{in.Device}
	} else {
		for _, d := range s.cfg.Devices {
			targets = append(targets, d.ID)
		}
	}
	res, err := s.db.Enqueue(r.Context(), targets, m, in.Icon, in.SmallIcon, ts, ts+ttl*1000, s.cfg.QueueLimit)
	if errors.Is(err, store.ErrIcon) {
		fail(w, 400, "unknown_icon")
		return
	}
	if err != nil {
		s.dbError(w, err)
		return
	}
	s.logDrops(res.Dropped)
	for id, seq := range res.Seqs {
		s.log.Info("enqueued", "device", id, "seq", seq, "id", res.ID, "op", m.Op)
		s.slots[id].notify()
	}
	reply(w, 200, res)
}

func (s *Server) logDrops(drops []store.Drop) {
	for _, d := range drops {
		s.log.Info("dropped", "device", d.Device, "seq", d.Seq, "reason", d.Reason)
	}
}

func (s *Server) Cleanup(ctx context.Context) {
	expired, err := s.db.Cleanup(ctx, time.Now())
	if err != nil && !errors.Is(err, context.Canceled) {
		s.log.Error("cleanup_failed", "error", err)
		return
	}
	s.logDrops(expired)
}
