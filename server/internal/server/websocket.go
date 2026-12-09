package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/coder/websocket"

	"xpush/server/internal/protocol"
	"xpush/server/internal/store"
)

type slot struct {
	mu       sync.Mutex
	nextID   atomic.Uint64
	latestID uint64
	active   *session
	sessions map[*session]bool
}

type session struct {
	id         uint64
	device     string
	hash       string
	conn       *websocket.Conn
	ctx        context.Context
	cancel     context.CancelCauseFunc
	start      time.Time
	wake       chan struct{}
	fcmCapable bool        // set once in activate, read by the delivery goroutine
	statusDue  atomic.Bool // an unsolicited fcm_status_res is to be sent
	// statusMu orders fcm_status_res frames: a control reply (change, snapshot,
	// write) and a pushed status (snapshot, write) from the delivery goroutine
	// never interleave, so the phone never sees an older snapshot last.
	statusMu      sync.Mutex
	activityMu    sync.Mutex
	lastActivity  time.Time
	lastHeartbeat time.Time // Owned by the reader.
}

var (
	errRevoked  = errors.New("revoked")
	errReplaced = errors.New("replaced")
	errWrite    = errors.New("write_failed")
	errStorage  = errors.New("database_error")
	errRead     = errors.New("read_failed")
	errClosed   = errors.New("peer_closed")
	errTimeout  = errors.New("read_timeout")
)

func (ss *session) touch() time.Duration {
	ss.activityMu.Lock()
	defer ss.activityMu.Unlock()
	now := time.Now()
	idle := now.Sub(ss.lastActivity)
	ss.lastActivity = now
	return idle
}

func (sl *slot) notify() {
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.active != nil {
		select {
		case sl.active.wake <- struct{}{}:
		default:
		}
	}
}

// fcmCapable reports whether the live session negotiated the fcm capability;
// nil when the device is offline and its module version is not known here.
func (sl *slot) fcmCapable() *bool {
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.active == nil {
		return nil
	}
	v := sl.active.fcmCapable
	return &v
}

func (sl *slot) since() *int64 {
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if sl.active == nil {
		return nil
	}
	ms := sl.active.start.UnixMilli()
	return &ms
}

func (s *Server) logConfirmations(device string, confirmed []store.Confirmation, err error) error {
	if errors.Is(err, store.ErrFutureAck) {
		return protocol.ErrFrame
	}
	if err != nil {
		return errStorage
	}
	for _, ack := range confirmed {
		s.log.Info("ack", "device", device, "seq", ack.Seq, "latency_ms", ack.LatencyMS, "err", ack.Result)
	}
	return nil
}

var clientVersion = regexp.MustCompile(`^[0-9A-Za-z.+-]{1,32}$`)

func parseClient(raw json.RawMessage) *store.ClientInfo {
	var fields map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil {
		return nil
	}
	readString := func(key string) string {
		var value string
		if json.Unmarshal(fields[key], &value) != nil {
			return ""
		}
		cleaned := make([]rune, 0, 64)
		for _, r := range value {
			if !unicode.IsControl(r) {
				cleaned = append(cleaned, r)
				if len(cleaned) == 64 {
					break
				}
			}
		}
		return string(cleaned)
	}
	c := store.ClientInfo{Version: readString("version"), Brand: readString("brand"), Model: readString("model"),
		Android: readString("android"), Root: readString("root")}
	if !clientVersion.MatchString(c.Version) {
		c.Version = ""
	}
	var sdk *int
	if json.Unmarshal(fields["sdk"], &sdk) == nil && sdk != nil && *sdk >= 0 && *sdk <= 1000 {
		c.SDK = sdk
	}
	if c == (store.ClientInfo{}) {
		return nil
	}
	return &c
}

func (s *Server) activate(sl *slot, ss *session, hello protocol.Request) error {
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	sl.mu.Lock()
	defer sl.mu.Unlock()
	if s.auth.Devices[ss.hash] != ss.device {
		return errRevoked
	}
	if ss.id <= sl.latestID {
		return errReplaced
	}
	confirmed, err := s.db.Resume(ss.ctx, ss.device, hello.Epoch, *hello.Ack, time.Now().UnixMilli())
	if err := s.logConfirmations(ss.device, confirmed, err); err != nil {
		return err
	}
	if sl.active != nil {
		sl.active.cancel(errReplaced)
	}
	sl.active, sl.latestID = ss, ss.id
	ss.fcmCapable = slices.Contains(hello.Caps, "fcm")
	if client := parseClient(hello.Client); client != nil {
		client.SeenAt = time.Now().UnixMilli()
		if err := s.db.ReportClient(ss.ctx, ss.device, *client); err != nil {
			return errStorage
		}
	}
	return nil
}

func (ss *session) write(frame any) error {
	if err := protocol.Write(ss.ctx, ss.conn, frame); err != nil {
		return errWrite
	}
	ss.touch()
	return nil
}

func (ss *session) read(timeout time.Duration) (protocol.Request, error) {
	var req protocol.Request
	err := protocol.Read(ss.ctx, ss.conn, timeout, &req)
	switch {
	case err == nil:
		return req, nil
	case errors.Is(err, context.DeadlineExceeded):
		return req, errTimeout
	case errors.Is(err, protocol.ErrFrame):
		return req, protocol.ErrFrame
	case websocket.CloseStatus(err) != -1:
		return req, errClosed
	default:
		return req, errRead
	}
}

func (s *Server) websocket(w http.ResponseWriter, r *http.Request, hash string) {
	s.wsHandlers.Add(1)
	defer s.wsHandlers.Done()
	// Registration and the HTTP upgrade share the same credential snapshot.
	s.authMu.RLock()
	id := s.auth.Devices[hash]
	if id == "" {
		s.authMu.RUnlock()
		fail(w, 401, "unauthorized")
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		s.authMu.RUnlock()
		return
	}
	conn.SetReadLimit(16 << 10)
	ctx, cancel := context.WithCancelCause(r.Context())
	sl := s.slot(id, true)
	now := time.Now()
	ss := &session{id: sl.nextID.Add(1), device: id, hash: hash, conn: conn, ctx: ctx, cancel: cancel, start: now, lastActivity: now, wake: make(chan struct{}, 1)}
	sl.mu.Lock()
	sl.sessions[ss] = true
	sl.mu.Unlock()
	s.authMu.RUnlock()
	s.log.Info("connected", "device", id, "connection_id", ss.id)
	var writer sync.WaitGroup
	defer func() {
		cancel(err)
		conn.CloseNow()
		writer.Wait()
		sl.mu.Lock()
		delete(sl.sessions, ss)
		if sl.active != nil && sl.active.id == ss.id {
			sl.active = nil
		}
		sl.mu.Unlock()
		s.log.Info("disconnected", "device", id, "connection_id", ss.id, "reason", context.Cause(ctx).Error(), "duration_ms", time.Since(now).Milliseconds())
	}()
	var hello protocol.Request
	hello, err = ss.read(2 * time.Hour)
	if err != nil {
		return
	}
	if hello.Type != "hello" || hello.Version != 1 || hello.Ack == nil || *hello.Ack < 0 {
		err = protocol.ErrFrame
		return
	}
	ss.touch()
	if err = s.activate(sl, ss, hello); err != nil {
		return
	}
	if err = ss.write(protocol.Response{Type: "hello_ok", Epoch: s.db.Epoch, Caps: s.serverCaps()}); err != nil {
		return
	}
	// Hand an FCM-capable client its takeover state right away so the module
	// page shows it without a separate round trip.
	if ss.fcmCapable && s.db.FCMEnabled() {
		if err = s.handleFCMStatus(ss, 0); err != nil {
			return
		}
	}
	writer.Go(func() { ss.cancel(s.deliver(ss)) })
	for {
		var req protocol.Request
		req, err = ss.read(2 * time.Hour)
		if err != nil {
			return
		}
		idle := ss.touch()
		if err = s.handle(sl, ss, req, idle); err != nil {
			return
		}
	}
}

func (s *Server) deliver(ss *session) error {
	var after int64
	for {
		if ss.ctx.Err() != nil {
			return context.Cause(ss.ctx)
		}
		if ss.statusDue.Swap(false) && ss.fcmCapable {
			if err := s.handleFCMStatus(ss, 0); err != nil {
				return err
			}
		}
		msg, dropped, err := s.db.Next(ss.ctx, ss.device, after, time.Now().UnixMilli())
		s.logDrops(dropped)
		if errors.Is(err, sql.ErrNoRows) {
			if s.deliverIdle != nil {
				s.deliverIdle(ss.device)
			}
			select {
			case <-ss.ctx.Done():
				return context.Cause(ss.ctx)
			case <-ss.wake:
				continue
			}
		}
		if err != nil {
			return errStorage
		}
		// A client that did not negotiate the fcm capability cannot act on
		// relayed messages; skip past them so their seq is not interleaved
		// with notifications this client must still receive.
		if msg.Op == "fcm" && !ss.fcmCapable {
			if err := s.db.MarkFCMSkipped(ss.ctx, ss.device, msg.Seq); err != nil {
				return errStorage
			}
			after = msg.Seq
			continue
		}
		written, err := s.writeDelivery(ss, msg)
		if err != nil {
			return err
		}
		if written {
			after = msg.Seq
		}
	}
}

func (s *Server) writeDelivery(ss *session, msg protocol.Delivery) (bool, error) {
	marked, err := s.db.MarkDispatched(ss.ctx, ss.device, msg.Seq, time.Now().UnixMilli())
	if err != nil {
		return false, errStorage
	}
	if !marked {
		return false, nil
	}
	if err := ss.write(msg); err != nil {
		return false, err
	}
	s.log.Info("dispatched", "device", ss.device, "connection_id", ss.id, "seq", msg.Seq)
	return true, nil
}

func (s *Server) handle(sl *slot, ss *session, req protocol.Request, idle time.Duration) error {
	switch req.Type {
	case "ack":
		if req.Seq == nil || *req.Seq < 1 {
			return protocol.ErrFrame
		}
		// Keep revocation and replacement ordered with acknowledgment writes.
		s.authMu.RLock()
		defer s.authMu.RUnlock()
		if s.auth.Devices[ss.hash] != ss.device {
			return errRevoked
		}
		sl.mu.Lock()
		defer sl.mu.Unlock()
		if sl.active == nil || sl.active.id != ss.id {
			return errReplaced
		}
		confirmed, err := s.db.Ack(ss.ctx, ss.device, *req.Seq, req.Error, time.Now().UnixMilli())
		return s.logConfirmations(ss.device, confirmed, err)
	case "p":
		now := time.Now()
		var interval *int64
		if !ss.lastHeartbeat.IsZero() {
			ms := now.Sub(ss.lastHeartbeat).Milliseconds()
			interval = &ms
		}
		ss.lastHeartbeat = now
		s.log.Info("heartbeat", "device", ss.device, "connection_id", ss.id, "since_activity_ms", idle.Milliseconds(), "interval_ms", interval)
		if err := s.db.Heartbeat(ss.ctx, ss.device, now.UnixMilli(), interval); err != nil {
			return errStorage
		}
		if err := ss.write(protocol.Response{Type: "P"}); err != nil {
			return err
		}
		// The radio is up for this heartbeat anyway: let the delivery loop
		// flush messages queued without a wake (normal-priority FCM).
		select {
		case ss.wake <- struct{}{}:
		default:
		}
		return nil
	case "icon":
		if !shaPattern.MatchString(req.SHA) {
			return protocol.ErrFrame
		}
		data, err := s.db.Icon(ss.ctx, strings.ToLower(req.SHA))
		out := protocol.Response{Type: "icon", SHA: req.SHA, PNG: data}
		if errors.Is(err, sql.ErrNoRows) {
			out.Error = "not_found"
		} else if err != nil {
			return errStorage
		}
		return ss.write(out)
	case "fcm_creds":
		sl.mu.Lock()
		active := sl.active != nil && sl.active.id == ss.id
		sl.mu.Unlock()
		if !active {
			return errReplaced
		}
		return s.handleFCMCreds(ss, req)
	case "fcm_disable":
		return s.handleFCMDisable(ss, req.ID)
	case "fcm_status":
		return s.handleFCMStatus(ss, req.ID)
	default:
		return protocol.ErrFrame
	}
}
