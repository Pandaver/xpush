package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"xpush/server/internal/fcm"
	"xpush/server/internal/protocol"
	"xpush/server/internal/store"
)

// wakeDevice notifies a device's live WS session that new work is queued.
func (s *Server) wakeDevice(device string) {
	if sl := s.slot(device, false); sl != nil {
		sl.notify()
	}
}

// pushFCMStatus queues an unsolicited fcm_status_res for a device's live
// session: the relay's health changed, and a phone that blocks GMS's own
// connection needs to know when to hand FCM back. A change the server noticed
// itself (fcm.Manager.OnState) rides the device's next heartbeat, so the server
// still never wakes the phone on its own; an admin action is sent at once.
func (s *Server) pushFCMStatus(device string, wake bool) {
	sl := s.slot(device, false)
	if sl == nil {
		return
	}
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.active != nil {
		sl.active.statusDue.Store(true)
		if wake {
			select {
			case sl.active.wake <- struct{}{}:
			default:
			}
		}
	}
}

// serverCaps advertises optional protocol features in hello_ok. "fcm_id": FCM
// control frames carry an id that the fcm_status_res answering them echoes.
func (s *Server) serverCaps() []string {
	if s.db.FCMEnabled() {
		// "fcm_gms": GMS's own messages are relayed, and relay health changes
		// are sent to the phone, so a phone may block GMS's own connection.
		return []string{"fcm", "fcm_id", "fcm_gms"}
	}
	return nil
}

// StartFCM launches the per-device MCS managers once the server context exists.
func (s *Server) StartFCM(ctx context.Context) {
	if s.fcm == nil || !s.db.FCMEnabled() {
		return
	}
	if err := s.fcm.Start(ctx); err != nil {
		s.log.Warn("fcm_start", "err", err)
	}
}

func (s *Server) fcmCleanup(ctx context.Context) {
	if !s.db.FCMEnabled() {
		return
	}
	if err := s.db.FCMCleanup(ctx, time.Now().UnixMilli(), 28*24*3600*1000, 500); err != nil {
		s.log.Warn("fcm_cleanup", "err", err)
	}
}

func decUint64(v string) (uint64, bool) {
	if len(v) == 0 || len(v) > 20 {
		return 0, false
	}
	n, err := strconv.ParseUint(v, 10, 64)
	return n, err == nil
}

// --- device-facing WS frames ---

// handleFCMCreds stores uploaded MCS credentials and enables the relay. Called
// from the active session's read loop. A refresh or resume only updates a
// credential the server still holds; a fresh upload (the page asked for consent)
// may create one.
func (s *Server) handleFCMCreds(ss *session, req protocol.Request) error {
	ss.statusMu.Lock()
	defer ss.statusMu.Unlock()
	reply := func(extra map[string]any) error { return ss.write(s.fcmStatusFrame(ss, req.ID, extra)) }
	if !s.db.FCMEnabled() {
		return reply(map[string]any{"error": "fcm_unavailable"})
	}
	aid, okA := decUint64(req.AndroidID)
	tok, okT := decUint64(req.SecurityToken)
	if !okA || !okT {
		return reply(map[string]any{"error": "bad_request"})
	}
	now, androidID := time.Now().UnixMilli(), strconv.FormatUint(aid, 10)
	var err error
	switch {
	case req.Refresh:
		_, err = s.db.UpdateFCMCreds(ss.ctx, ss.device, androidID, tok, now, true)
	case req.Resume:
		_, err = s.db.UpdateFCMCreds(ss.ctx, ss.device, androidID, tok, now, false)
	default:
		_, err = s.db.SetFCMCreds(ss.ctx, ss.device, androidID, tok, now)
	}
	if errors.Is(err, store.ErrFCMNotEnabled) {
		code := "not_enabled"
		if req.Resume {
			code = "no_creds"
		}
		return reply(map[string]any{"error": code})
	} else if err != nil {
		s.log.Warn("fcm_creds", "device", ss.device, "err", err)
		return reply(map[string]any{"error": "store_error"})
	}
	s.fcm.Enable(ss.device)
	s.log.Info("fcm_enabled", "device", ss.device)
	return reply(nil)
}

// handleFCMDisable lets the device turn off its own takeover.
func (s *Server) handleFCMDisable(ss *session, id uint64) error {
	ss.statusMu.Lock()
	defer ss.statusMu.Unlock()
	if err := s.db.SetFCMEnabled(ss.ctx, ss.device, false, time.Now().UnixMilli()); err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.log.Warn("fcm_disable", "device", ss.device, "err", err)
		return ss.write(s.fcmStatusFrame(ss, id, map[string]any{"error": "store_error"}))
	}
	s.fcm.Disable(ss.device)
	s.log.Info("fcm_disabled", "device", ss.device)
	return ss.write(s.fcmStatusFrame(ss, id, nil))
}

func (s *Server) handleFCMStatus(ss *session, id uint64) error {
	ss.statusMu.Lock()
	defer ss.statusMu.Unlock()
	return ss.write(s.fcmStatusFrame(ss, id, nil))
}

// fcmStatusFrame builds a fcm_status_res frame describing the device's relay.
func (s *Server) fcmStatusFrame(ss *session, id uint64, extra map[string]any) map[string]any {
	var st fcm.State
	if s.fcm != nil {
		st = s.fcm.Status(ss.device)
	}
	d, _ := s.db.GetFCMDevice(ss.ctx, ss.device)
	// Per-app 24-hour counters let the module page show what is being relayed.
	// Capped so the frame stays far below the client's 128 KiB message limit.
	stats, _ := s.db.FCMStats(ss.ctx, ss.device, time.Now().UnixMilli())
	if stats == nil {
		stats = []store.FCMAppStat{}
	}
	var total int64
	kept := make([]store.FCMAppStat, 0, min(len(stats), fcmStatusApps))
	for _, a := range stats {
		total += a.Recv
		if len(kept) < fcmStatusApps && len(a.Pkg) <= 255 {
			kept = append(kept, a)
		}
	}
	if !d.Enabled {
		st.MCS = "stopped"
	}
	// How long the relay has been without a connection; a phone that blocks
	// GMS hands FCM back to it after fcm.DownNotify.
	var downMs int64
	if st.MCS != "connected" && st.MCS != "stopped" && st.DownSince > 0 {
		downMs = max(time.Now().UnixMilli()-st.DownSince, 0)
	}
	frame := map[string]any{
		"t":             "fcm_status_res",
		"available":     s.db.FCMEnabled(),
		"enabled":       d.Enabled,
		"has_creds":     d.HasCreds,
		"android_last4": last4(d.AndroidID),
		"mcs":           st.MCS,
		"last_connect":  st.LastConnect,
		"mcs_down_ms":   downMs,
		"last_error":    truncate(st.LastError, 300),
		"last_checkin":  d.LastCheckin,
		"stats":         kept,
		"recv_24h":      total,
		"apps_24h":      len(stats),
	}
	if id != 0 {
		frame["id"] = id
	}
	for k, v := range extra {
		frame[k] = v
	}
	// Belt and braces: the client drops messages over 128 KiB, and this frame is
	// sent on every handshake. Shed the per-app list rather than risk a loop.
	if b, err := json.Marshal(frame); err != nil || len(b) > 64<<10 {
		frame["stats"] = []store.FCMAppStat{}
		frame["stats_dropped"] = true
	}
	return frame
}

// truncate shortens s to at most n bytes without splitting a UTF-8 sequence.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// fcmStatusApps bounds the per-app list in fcm_status_res (busiest apps first).
const fcmStatusApps = 60

func last4(s string) string {
	if len(s) <= 4 {
		return s
	}
	return s[len(s)-4:]
}

// --- admin API ---

func (s *Server) adminFCM(w http.ResponseWriter, r *http.Request, rt adminRoute) {
	ctx := r.Context()
	if !s.db.FCMEnabled() && r.Method == "GET" && rt.key == "" {
		reply(w, 200, map[string]any{"available": false, "devices": []any{}})
		return
	}
	switch rt.endpoint {
	case "fcm":
		if rt.key == "" { // list
			out, err := s.fcmDevices(ctx, time.Now())
			if err != nil {
				s.dbError(w, err)
				return
			}
			reply(w, 200, map[string]any{"available": true, "devices": out})
			return
		}
		switch r.Method {
		case "GET":
			s.adminFCMDevice(w, r, rt.key)
		case "DELETE":
			if err := s.db.DeleteFCM(ctx, rt.key); err != nil {
				s.dbError(w, err)
				return
			}
			s.fcm.Disable(rt.key)
			s.pushFCMStatus(rt.key, true)
			reply(w, 200, map[string]any{"ok": true})
		}
	case "fcm/reconnect":
		s.fcm.Refresh(rt.key)
		reply(w, 200, map[string]any{"ok": true})
	case "fcm/disable":
		if err := s.db.SetFCMEnabled(ctx, rt.key, false, time.Now().UnixMilli()); err != nil {
			s.dbError(w, err)
			return
		}
		s.fcm.Disable(rt.key)
		s.pushFCMStatus(rt.key, true)
		reply(w, 200, map[string]any{"ok": true})
	case "fcm/enable":
		if err := s.db.SetFCMEnabled(ctx, rt.key, true, time.Now().UnixMilli()); err != nil {
			s.dbError(w, err)
			return
		}
		s.fcm.Enable(rt.key)
		s.pushFCMStatus(rt.key, true)
		reply(w, 200, map[string]any{"ok": true})
	case "fcm/allow":
		var body struct {
			Pkg           string `json:"pkg"`
			Allowed       bool   `json:"allowed"`
			AllPriorities bool   `json:"all_priorities"`
		}
		if !adminJSON(w, r, &body) {
			return
		}
		if !packageName.MatchString(body.Pkg) {
			fail(w, 400, "invalid_input")
			return
		}
		if err := s.db.SetFCMAllow(ctx, rt.key, body.Pkg, body.Allowed, body.AllPriorities); err != nil {
			s.dbError(w, err)
			return
		}
		reply(w, 200, map[string]any{"ok": true})
	}
}

// fcmDevices lists every device holding FCM credentials, paused ones
// included, with its live connection state and 24-hour counters.
func (s *Server) fcmDevices(ctx context.Context, now time.Time) ([]map[string]any, error) {
	devices, err := s.db.ListFCMDevices(ctx)
	if err != nil {
		return nil, err
	}
	totals, err := s.db.FCMDeviceTotals(ctx, now.UnixMilli())
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, len(devices))
	for _, d := range devices {
		st := s.fcm.Status(d.Device)
		mcs := st.MCS
		if !d.Enabled {
			mcs = "stopped"
		}
		out = append(out, map[string]any{"device": d.Device, "enabled": d.Enabled, "has_creds": d.HasCreds,
			"android_last4": last4(d.AndroidID), "mcs": mcs, "last_connect": st.LastConnect,
			"last_error": st.LastError, "last_checkin": d.LastCheckin, "totals": totals[d.Device]})
	}
	return out, nil
}

// fcmOverview is the FCM block of the admin overview: availability, devices,
// and an hourly series aligned with the push chart.
func (s *Server) fcmOverview(ctx context.Context, now time.Time, start int64) (map[string]any, error) {
	if !s.db.FCMEnabled() {
		return map[string]any{"available": false}, nil
	}
	devices, err := s.fcmDevices(ctx, now)
	if err != nil {
		return nil, err
	}
	series, err := s.db.FCMSeries(ctx, start)
	if err != nil {
		return nil, err
	}
	return map[string]any{"available": true, "devices": devices, "series": series}, nil
}

func (s *Server) adminFCMDevice(w http.ResponseWriter, r *http.Request, device string) {
	ctx := r.Context()
	d, err := s.db.GetFCMDevice(ctx, device)
	if err != nil {
		s.dbError(w, err)
		return
	}
	stats, err := s.db.FCMStats(ctx, device, time.Now().UnixMilli())
	if err != nil {
		s.dbError(w, err)
		return
	}
	allow, err := s.db.ListFCMAllow(ctx, device)
	if err != nil {
		s.dbError(w, err)
		return
	}
	st := s.fcm.Status(device)
	if !d.Enabled {
		st.MCS = "stopped"
	}
	// How long the relay has been without a connection; a phone that blocks
	// GMS hands FCM back to it after fcm.DownNotify.
	var downMs int64
	if st.MCS != "connected" && st.MCS != "stopped" && st.DownSince > 0 {
		downMs = max(time.Now().UnixMilli()-st.DownSince, 0)
	}
	reply(w, 200, map[string]any{
		"device": device, "enabled": d.Enabled, "has_creds": d.HasCreds,
		"android_last4": last4(d.AndroidID), "last_checkin": d.LastCheckin,
		"mcs": st.MCS, "last_connect": st.LastConnect, "last_error": st.LastError,
		"mcs_down_ms": downMs, "stats": stats, "allow": allow,
	})
}
