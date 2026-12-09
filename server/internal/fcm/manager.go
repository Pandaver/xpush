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

// DownNotify is how long the MCS connection may stay down before the device is
// told, so a phone that blocks GMS's own connection can hand FCM back to GMS.
const DownNotify = 5 * time.Minute

// systemBlocked are packages the relay never injects into, regardless of the
// allow list. GMS itself is not among them: with the takeover GMS's own
// connection may be blocked on the phone, so its messages (Find My Device,
// sign-in prompts) are relayed and injected into GMS like any app's.
var systemBlocked = map[string]bool{
	"android":                           true,
	"com.google.android.gsf":            true,
	"com.google.android.gms.persistent": true,
}

// State is an in-memory per-device status snapshot for the admin UI.
type State struct {
	MCS         string // connecting | connected | auth_failed | error | stopped
	LastConnect int64
	LastError   string
	// DownSince is when the connection was last lost (or the worker started),
	// in Unix ms; 0 while connected.
	DownSince int64
}

// Manager runs one MCS connection per enabled device.
type Manager struct {
	store *store.Store
	cfg   Config
	log   *slog.Logger
	wake  func(device string) // notify a device's WS session that work is queued
	// OnState, if set, is called when a device's relay health changes in a way
	// the phone acts on: connected after a long outage, down for DownNotify,
	// or auth failure. Set before Start. Enable/Disable do not call it: the
	// device's own requests are answered directly and admin actions push the
	// status themselves.
	OnState func(device string)

	mu      sync.Mutex
	workers map[string]context.CancelFunc
	// gens numbers each device's worker; a replaced worker's late state
	// writes are ignored.
	gens   map[string]uint64
	states map[string]State
	parent context.Context
}

func NewManager(st *store.Store, cfg Config, log *slog.Logger, wake func(string)) *Manager {
	return &Manager{store: st, cfg: cfg, log: log, wake: wake,
		workers: map[string]context.CancelFunc{}, gens: map[string]uint64{}, states: map[string]State{}}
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
	m.gens[device]++
	// Publish the new worker's state now, so a reply sent before it runs does
	// not report the replaced worker's connection.
	prev := m.states[device]
	m.states[device] = State{MCS: "connecting", LastConnect: prev.LastConnect, DownSince: time.Now().UnixMilli()}
	go m.runDevice(ctx, device, m.gens[device])
}

func (m *Manager) changed(device string) {
	if m.OnState != nil {
		go m.OnState(device)
	}
}

// Disable stops a device's worker. Credentials are removed separately.
func (m *Manager) Disable(device string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cancel, ok := m.workers[device]; ok {
		cancel()
		delete(m.workers, device)
	}
	m.gens[device]++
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

// setState records the state of worker generation gen; a worker that has been
// replaced or stopped meanwhile no longer writes.
func (m *Manager) setState(device string, gen uint64, s State) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gens[device] != gen {
		return
	}
	// Keep the last successful connect time across connecting/error/stopped
	// transitions; only a fresh "connected" state carries a new LastConnect.
	if s.LastConnect == 0 {
		s.LastConnect = m.states[device].LastConnect
	}
	m.states[device] = s
}

// outage tracks one worker's time without a connection, so the phone is told
// once when it has lasted DownNotify and again when the connection is back.
type outage struct {
	since     int64 // Unix ms when the connection was lost; 0 while connected
	notified  bool
	connected bool // this worker has connected at least once
}

func (m *Manager) runDevice(ctx context.Context, device string, gen uint64) {
	attempt := 0
	down := &outage{since: time.Now().UnixMilli()}
	for {
		if ctx.Err() != nil {
			return
		}
		start := time.Now()
		var runErr error
		h := &deviceHandler{m: m, device: device, gen: gen, down: down}
		aidStr, token, _, err := m.store.FCMCreds(ctx, device)
		if errors.Is(err, store.ErrFCMNotEnabled) {
			// Paused or cleared meanwhile: nothing to run.
			m.setState(device, gen, State{MCS: "stopped"})
			m.changed(device)
			return
		}
		var aid uint64
		if err == nil {
			aid, err = strconv.ParseUint(aidStr, 10, 64)
		}
		if err != nil {
			// Unreadable credentials (a store error, or a changed
			// XPUSH_FCM_KEY): retry with backoff, so the outage clock below
			// still tells the phone to hand FCM back to GMS.
			runErr = errors.New("credentials: " + err.Error())
		} else {
			m.setState(device, gen, State{MCS: "connecting", DownSince: down.since})
			runErr = Run(ctx, m.cfg, Credentials{AndroidID: aid, SecurityToken: token}, h, m.log)
		}
		if ctx.Err() != nil {
			m.setState(device, gen, State{MCS: "stopped"})
			return
		}
		if h.connectedAt > 0 {
			down.since = time.Now().UnixMilli()
			m.log.Info("fcm disconnected", "device", device, "err", errString(runErr),
				"duration_ms", down.since-h.connectedAt)
		} else {
			m.log.Info("fcm connect failed", "device", device, "err", errString(runErr))
		}
		if errors.Is(runErr, ErrAuth) {
			m.setState(device, gen, State{MCS: "auth_failed", LastError: runErr.Error(), DownSince: down.since})
			m.log.Warn("fcm auth failed; stopping worker", "device", device, "err", runErr)
			m.changed(device)
			return
		}
		m.setState(device, gen, State{MCS: "error", LastError: errString(runErr), DownSince: down.since})
		if time.Since(start) > time.Minute {
			attempt = 0
		}
		wait := time.After(backoff[min(attempt, len(backoff)-1)])
		attempt++
		for waiting := true; waiting; {
			// Tell the phone once the outage has lasted DownNotify, even in
			// the middle of a long backoff.
			var notify <-chan time.Time
			if !down.notified {
				notify = time.After(time.Until(time.UnixMilli(down.since).Add(DownNotify)))
			}
			select {
			case <-ctx.Done():
				m.setState(device, gen, State{MCS: "stopped"})
				return
			case <-notify:
				down.notified = true
				m.log.Info("fcm down", "device", device, "since", down.since)
				m.changed(device)
			case <-wait:
				waiting = false
			}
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
	m           *Manager
	device      string
	gen         uint64
	down        *outage
	connectedAt int64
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
	h.connectedAt = now
	h.m.setState(h.device, h.gen, State{MCS: "connected", LastConnect: now})
	if err := h.m.store.SetFCMCheckin(context.Background(), h.device, now); err != nil {
		h.m.log.Warn("fcm set checkin", "device", h.device, "err", err)
	}
	if h.down == nil {
		h.down = &outage{}
	}
	h.m.log.Info("fcm connected", "device", h.device, "down_ms", max(now-h.down.since, 0))
	// Tell the phone after a notified outage, and on the first connect of each
	// worker (an enable or resume), so it can block GMS again. It rides the
	// phone's next heartbeat.
	if h.down.notified || !h.down.connected {
		h.m.changed(h.device)
	}
	h.down.since, h.down.notified, h.down.connected = 0, false, true
}

func (h *deviceHandler) Handle(msg *DataMessageStanza) error {
	ctx := context.Background()
	now := time.Now().UnixMilli()
	pkg := msg.Category
	if pkg == "" || systemBlocked[pkg] {
		h.m.log.Info("fcm dropped", "device", h.device, "pkg", pkg, "from", msg.From)
		return nil // consume+ack, never inject into system packages
	}
	allowed, allPriorities, err := h.m.store.FCMAllowed(ctx, h.device, pkg)
	if err != nil {
		return err // DB error: do not ack, retry later
	}
	m := buildMessage(msg)
	if !allowed {
		_ = h.m.store.FCMCountFiltered(ctx, h.device, pkg, now)
		h.m.log.Info("fcm filtered", "device", h.device, "pkg", pkg)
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
	h.m.log.Info("fcm relayed", "device", h.device, "pkg", pkg, "priority", m.Priority,
		"seq", seq, "duplicate", dup, "wake", wake)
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
