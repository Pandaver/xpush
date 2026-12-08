package server

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"xpush/server/internal/fcm"
)

// wakeDevice notifies a device's live WS session that new work is queued.
func (s *Server) wakeDevice(device string) {
	if sl := s.slot(device, false); sl != nil {
		sl.notify()
	}
}

// serverCaps advertises optional protocol features in hello_ok.
func (s *Server) serverCaps() []string {
	if s.db.FCMEnabled() {
		return []string{"fcm"}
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
// from the active session's read loop.
func (s *Server) handleFCMCreds(ss *session, androidID, securityToken string) error {
	if !s.db.FCMEnabled() {
		return ss.write(s.fcmStatusFrame(ss, map[string]any{"error": "fcm_unavailable"}))
	}
	aid, okA := decUint64(androidID)
	tok, okT := decUint64(securityToken)
	if !okA || !okT {
		return ss.write(s.fcmStatusFrame(ss, map[string]any{"error": "bad_request"}))
	}
	now := time.Now().UnixMilli()
	if _, err := s.db.SetFCMCreds(ss.ctx, ss.device, strconv.FormatUint(aid, 10), tok, now); err != nil {
		s.log.Warn("fcm_creds", "device", ss.device, "err", err)
		return ss.write(s.fcmStatusFrame(ss, map[string]any{"error": "store_error"}))
	}
	s.fcm.Enable(ss.device)
	s.log.Info("fcm_enabled", "device", ss.device)
	return ss.write(s.fcmStatusFrame(ss, nil))
}

// handleFCMDisable lets the device turn off its own takeover.
func (s *Server) handleFCMDisable(ss *session) error {
	if err := s.db.SetFCMEnabled(ss.ctx, ss.device, false, time.Now().UnixMilli()); err != nil {
		s.log.Warn("fcm_disable", "device", ss.device, "err", err)
	}
	s.fcm.Disable(ss.device)
	s.log.Info("fcm_disabled", "device", ss.device)
	return ss.write(s.fcmStatusFrame(ss, nil))
}

func (s *Server) handleFCMStatus(ss *session) error {
	return ss.write(s.fcmStatusFrame(ss, nil))
}

// fcmStatusFrame builds a fcm_status_res frame describing the device's relay.
func (s *Server) fcmStatusFrame(ss *session, extra map[string]any) map[string]any {
	var st fcm.State
	if s.fcm != nil {
		st = s.fcm.Status(ss.device)
	}
	d, _ := s.db.GetFCMDevice(ss.ctx, ss.device)
	frame := map[string]any{
		"t":             "fcm_status_res",
		"available":     s.db.FCMEnabled(),
		"enabled":       d.Enabled,
		"has_creds":     d.HasCreds,
		"android_last4": last4(d.AndroidID),
		"mcs":           st.MCS,
		"last_connect":  st.LastConnect,
		"last_error":    st.LastError,
		"last_checkin":  d.LastCheckin,
	}
	for k, v := range extra {
		frame[k] = v
	}
	return frame
}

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
			devices, err := s.db.ListFCMEnabled(ctx)
			if err != nil {
				s.dbError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(devices))
			for _, d := range devices {
				st := s.fcm.Status(d.Device)
				out = append(out, map[string]any{"device": d.Device, "android_last4": last4(d.AndroidID),
					"mcs": st.MCS, "last_connect": st.LastConnect, "last_checkin": d.LastCheckin})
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
		reply(w, 200, map[string]any{"ok": true})
	case "fcm/enable":
		if err := s.db.SetFCMEnabled(ctx, rt.key, true, time.Now().UnixMilli()); err != nil {
			s.dbError(w, err)
			return
		}
		s.fcm.Enable(rt.key)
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
	reply(w, 200, map[string]any{
		"device": device, "enabled": d.Enabled, "has_creds": d.HasCreds,
		"android_last4": last4(d.AndroidID), "last_checkin": d.LastCheckin,
		"mcs": st.MCS, "last_connect": st.LastConnect, "last_error": st.LastError,
		"stats": stats, "allow": allow,
	})
}
