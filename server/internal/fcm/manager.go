package fcm

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"xpush/server/internal/protocol"
	"xpush/server/internal/store"
)

const (
	receivedIDLimit = 500
	fcmQueueLimit   = 200
	ttlCapMs        = 24 * 3600 * 1000
	defaultTTLMs    = 24 * 3600 * 1000
)

var backoff = []time.Duration{5 * time.Second, 15 * time.Second, time.Minute, 5 * time.Minute, 15 * time.Minute}

// systemBlocked are packages the relay never injects into, regardless of the
// allow list.
var systemBlocked = map[string]bool{
	"android":                           true,
	"com.google.android.gms":            true,
	"com.google.android.gsf":            true,
	"com.google.android.gms.persistent": true,
}

// State is an in-memory per-device status snapshot for the admin UI.
type State struct {
	MCS         string // connecting | connected | auth_failed | error | stopped
	LastConnect int64
	LastError   string
}

// Manager runs one MCS connection per enabled device.
type Manager struct {
	store *store.Store
	cfg   Config
	log   *slog.Logger
	wake  func(device string) // notify a device's WS session that work is queued

	mu      sync.Mutex
	workers map[string]context.CancelFunc
	states  map[string]State
	parent  context.Context
}

func NewManager(st *store.Store, cfg Config, log *slog.Logger, wake func(string)) *Manager {
	return &Manager{store: st, cfg: cfg, log: log, wake: wake,
		workers: map[string]context.CancelFunc{}, states: map[string]State{}}
}

// Start launches workers for every enabled device and keeps running until ctx
// is cancelled.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	m.parent = ctx
	m.mu.Unlock()
	devices, err := m.store.ListFCMEnabled(ctx)
	if err != nil {
		return err
	}
	for _, d := range devices {
		m.Enable(d.Device)
	}
	return nil
}

// Enable starts (or restarts) the worker for a device.
func (m *Manager) Enable(device string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.parent == nil || m.parent.Err() != nil {
		return
	}
	if cancel, ok := m.workers[device]; ok {
		cancel()
	}
	ctx, cancel := context.WithCancel(m.parent)
	m.workers[device] = cancel
	go m.runDevice(ctx, device)
}

// Disable stops a device's worker. Credentials are removed separately.
func (m *Manager) Disable(device string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cancel, ok := m.workers[device]; ok {
		cancel()
		delete(m.workers, device)
	}
	m.states[device] = State{MCS: "stopped"}
}

// Refresh restarts a device after its credentials changed.
func (m *Manager) Refresh(device string) { m.Enable(device) }

// Status returns the current state for a device.
func (m *Manager) Status(device string) State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.states[device]
}

func (m *Manager) setState(device string, s State) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// Keep the last successful connect time across connecting/error/stopped
	// transitions; only a fresh "connected" state carries a new LastConnect.
	if s.LastConnect == 0 {
		s.LastConnect = m.states[device].LastConnect
	}
	m.states[device] = s
}

func (m *Manager) runDevice(ctx context.Context, device string) {
	attempt := 0
	for {
		if ctx.Err() != nil {
			return
		}
		aidStr, token, _, err := m.store.FCMCreds(ctx, device)
		if err != nil {
			m.setState(device, State{MCS: "error", LastError: err.Error()})
			return
		}
		aid, err := strconv.ParseUint(aidStr, 10, 64)
		if err != nil {
			m.setState(device, State{MCS: "error", LastError: "bad android_id"})
			return
		}
		m.setState(device, State{MCS: "connecting"})
		start := time.Now()
		h := &deviceHandler{m: m, device: device}
		runErr := Run(ctx, m.cfg, Credentials{AndroidID: aid, SecurityToken: token}, h, m.log)
		if ctx.Err() != nil {
			m.setState(device, State{MCS: "stopped"})
			return
		}
		if errors.Is(runErr, ErrAuth) {
			m.setState(device, State{MCS: "auth_failed", LastError: runErr.Error()})
			m.log.Warn("fcm auth failed; stopping worker", "device", device, "err", runErr)
			return
		}
		m.setState(device, State{MCS: "error", LastError: errString(runErr)})
		if time.Since(start) > time.Minute {
			attempt = 0
		}
		wait := backoff[min(attempt, len(backoff)-1)]
		attempt++
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// deviceHandler bridges one connection's events to the store.
type deviceHandler struct {
	m      *Manager
	device string
}

func (h *deviceHandler) Received() []string {
	ids, err := h.m.store.FCMReceivedIDs(context.Background(), h.device, receivedIDLimit)
	if err != nil {
		h.m.log.Warn("fcm received ids", "device", h.device, "err", err)
	}
	return ids
}

func (h *deviceHandler) OnConnected(lr *LoginResponse) {
	now := time.Now().UnixMilli()
	h.m.setState(h.device, State{MCS: "connected", LastConnect: now})
	if err := h.m.store.SetFCMCheckin(context.Background(), h.device, now); err != nil {
		h.m.log.Warn("fcm set checkin", "device", h.device, "err", err)
	}
	h.m.log.Info("fcm connected", "device", h.device)
}

func (h *deviceHandler) Handle(msg *DataMessageStanza) error {
	ctx := context.Background()
	now := time.Now().UnixMilli()
	pkg := msg.Category
	if pkg == "" || systemBlocked[pkg] {
		return nil // consume+ack, never inject into system packages
	}
	allowed, allPriorities, err := h.m.store.FCMAllowed(ctx, h.device, pkg)
	if err != nil {
		return err // DB error: do not ack, retry later
	}
	m := buildMessage(msg)
	if !allowed {
		_ = h.m.store.FCMCountFiltered(ctx, h.device, pkg, now)
		return nil // consume+ack but do not relay
	}
	// Like Android in Doze, a normal-priority message is not worth waking the
	// phone for: queue it without a wake so it rides along with the device's
	// next heartbeat (or any other delivery), unless the app is set to relay
	// every priority immediately.
	wake := allPriorities || m.Priority != "normal"
	expires := now + ttlFor(msg.TTL)
	seq, dup, err := h.m.store.EnqueueFCM(ctx, h.device, m, msg.PersistentID, now, expires, fcmQueueLimit)
	if err != nil {
		return err
	}
	if !dup && seq > 0 && wake && h.m.wake != nil {
		h.m.wake(h.device)
	}
	return nil
}

func ttlFor(ttl int32) int64 {
	if ttl <= 0 {
		return defaultTTLMs
	}
	ms := int64(ttl) * 1000
	if ms > ttlCapMs {
		return ttlCapMs
	}
	return ms
}

// buildMessage converts an inbound MCS data message into an XPush relay message.
func buildMessage(msg *DataMessageStanza) protocol.Message {
	data := make(map[string]string, len(msg.AppData))
	for _, a := range msg.AppData {
		data[a.Key] = a.Value
	}
	priority := firstNonEmpty(data["google.delivered_priority"], data["google.original_priority"], data["google.priority"])
	id := msg.ID
	if id == "" {
		id = msg.PersistentID
	}
	m := protocol.Message{
		Op:         "fcm",
		To:         msg.Category,
		From:       msg.From,
		MessageID:  id,
		CollapseID: msg.Token,
		SentTime:   msg.Sent * 1000,
		TTL:        msg.TTL,
		Priority:   priority,
		Data:       data,
		// For op=fcm, UserID carries the Android user *serial*; the daemon
		// resolves it to a UserHandle before injecting.
		UserID: int(msg.DeviceUserID),
	}
	if len(msg.RawData) > 0 {
		m.RawData = base64.StdEncoding.EncodeToString(msg.RawData)
	}
	return m
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if v != "" {
			return v
		}
	}
	return ""
}
