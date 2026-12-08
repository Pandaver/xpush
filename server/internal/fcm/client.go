package fcm

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"
)

const (
	mcsHost      = "mtalk.google.com:5228"
	mcsServer    = "mtalk.google.com"
	maxFrameSize = 1 << 20 // 1 MiB hard cap on a single MCS frame
	dialTimeout  = 10 * time.Second
	loginTimeout = 15 * time.Second
	writeTimeout = 15 * time.Second
	minHeartbeat = 60 * time.Second
	maxHeartbeat = 15 * time.Minute
	defHeartbeat = 5 * time.Minute
)

// ErrAuth marks an authentication failure: the manager must stop reconnecting
// until credentials are refreshed.
var ErrAuth = errors.New("fcm: authentication failed")

// Credentials is one device's GMS check-in identity.
type Credentials struct {
	AndroidID     uint64
	SecurityToken uint64
}

// Handler is implemented by the per-device manager. All methods are called from
// the connection's read goroutine, one at a time.
type Handler interface {
	// Handle durably accepts an inbound message (persist + enqueue,
	// idempotent by persistent id). Returning nil means it is safe to ack to
	// Google; returning an error leaves it unacked for redelivery.
	Handle(*DataMessageStanza) error
	// Received returns persistent ids to report in LoginRequest so the server
	// does not redeliver messages we already handled.
	Received() []string
	// OnConnected fires once per connection, right after a successful login.
	OnConnected(*LoginResponse)
}

// Config tunes a connection.
type Config struct {
	ClientID    string // LoginRequest.id; e.g. "android-31"
	NetworkType int32  // 1 = Wi-Fi style; cosmetic to the server
}

// Conn is a single live MCS connection. Create one with Run.
type Conn struct {
	nc  net.Conn
	br  *bufio.Reader
	log *slog.Logger

	wmu         sync.Mutex // serializes writes + the version-byte latch
	sentVersion bool
	gotVersion  bool

	smu      sync.Mutex
	inStream int32 // count of stanzas received this connection
}

// Run dials mtalk, logs in with creds, and services the connection until it
// fails or ctx is cancelled. It returns ErrAuth for credential failures and a
// transient error otherwise.
func Run(ctx context.Context, cfg Config, creds Credentials, h Handler, log *slog.Logger) error {
	dialer := &tls.Dialer{Config: &tls.Config{ServerName: mcsServer, MinVersion: tls.VersionTLS12}}
	dctx, cancel := context.WithTimeout(ctx, dialTimeout)
	nc, err := dialer.DialContext(dctx, "tcp", mcsHost)
	cancel()
	if err != nil {
		return fmt.Errorf("fcm: dial: %w", err)
	}
	c := &Conn{nc: nc, br: bufio.NewReaderSize(nc, 16<<10), log: log}

	// Closing the socket on cancellation unblocks the read loop.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			_ = nc.Close()
		case <-stop:
		}
	}()
	defer nc.Close()

	lr, err := c.login(creds, cfg, h.Received())
	if err != nil {
		return err
	}
	h.OnConnected(lr)

	interval := heartbeatInterval(lr)
	hbCtx, hbCancel := context.WithCancel(ctx)
	defer hbCancel()
	go c.heartbeatLoop(hbCtx, interval)

	return c.readLoop(ctx, interval, h)
}

func heartbeatInterval(lr *LoginResponse) time.Duration {
	d := defHeartbeat
	if lr != nil && lr.HeartbeatConfig != nil && lr.HeartbeatConfig.IntervalMs > 0 {
		d = time.Duration(lr.HeartbeatConfig.IntervalMs) * time.Millisecond
	}
	if d < minHeartbeat {
		d = minHeartbeat
	}
	if d > maxHeartbeat {
		d = maxHeartbeat
	}
	return d
}

func (c *Conn) login(creds Credentials, cfg Config, received []string) (*LoginResponse, error) {
	id := cfg.ClientID
	if id == "" {
		id = "android-31"
	}
	aid := fmt.Sprintf("%d", creds.AndroidID)
	req := &LoginRequest{
		ID:                   id,
		Domain:               "mcs.android.com",
		User:                 aid,
		Resource:             aid,
		AuthToken:            fmt.Sprintf("%d", creds.SecurityToken),
		DeviceID:             fmt.Sprintf("android-%x", creds.AndroidID),
		Settings:             []Setting{{Name: "new_vc", Value: "1"}},
		ReceivedPersistentID: received,
		UseRMQ2:              true,
		AuthService:          authServiceAndroid,
		NetworkType:          cfg.NetworkType,
	}
	_ = c.nc.SetWriteDeadline(time.Now().Add(loginTimeout))
	if err := c.writeFrame(tagLoginRequest, req.Marshal()); err != nil {
		return nil, fmt.Errorf("fcm: send login: %w", err)
	}
	_ = c.nc.SetReadDeadline(time.Now().Add(loginTimeout))
	tag, payload, err := c.readFrame()
	if err != nil {
		return nil, fmt.Errorf("fcm: read login response: %w", err)
	}
	c.recvBump()
	if tag == tagClose {
		return nil, fmt.Errorf("%w: server closed during login", ErrAuth)
	}
	if tag == tagStreamErrorStanza {
		se := &StreamErrorStanza{}
		_ = se.Unmarshal(payload)
		return nil, fmt.Errorf("%w: stream error %q", ErrAuth, se.Type)
	}
	if tag != tagLoginResponse {
		return nil, fmt.Errorf("fcm: unexpected tag %d before login response", tag)
	}
	lr := &LoginResponse{}
	if err := lr.Unmarshal(payload); err != nil {
		return nil, fmt.Errorf("fcm: parse login response: %w", err)
	}
	if lr.Error != nil {
		return nil, fmt.Errorf("%w: code %d %s", ErrAuth, lr.Error.Code, lr.Error.Message)
	}
	return lr, nil
}

func (c *Conn) readLoop(ctx context.Context, interval time.Duration, h Handler) error {
	readTimeout := 2*interval + time.Minute
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = c.nc.SetReadDeadline(time.Now().Add(readTimeout))
		tag, payload, err := c.readFrame()
		if err != nil {
			return fmt.Errorf("fcm: read: %w", err)
		}
		c.recvBump()
		switch tag {
		case tagHeartbeatPing:
			if err := c.sendHeartbeatAck(); err != nil {
				return err
			}
		case tagHeartbeatAck:
			// liveness confirmation; nothing to do
		case tagClose:
			return errors.New("fcm: server sent Close")
		case tagStreamErrorStanza:
			se := &StreamErrorStanza{}
			_ = se.Unmarshal(payload)
			return fmt.Errorf("fcm: stream error %q: %s", se.Type, se.Text)
		case tagIqStanza:
			// Server-initiated iq (e.g. selective/stream ack requests). We keep
			// our own received tracking; nothing required beyond carrying
			// last_stream_id_received on our next outbound frame.
		case tagDataMessageStanza:
			msg := &DataMessageStanza{}
			if err := msg.Unmarshal(payload); err != nil {
				c.log.Warn("fcm: bad data message", "err", err)
				continue
			}
			if err := h.Handle(msg); err != nil {
				c.log.Warn("fcm: handle failed, leaving unacked", "err", err, "from", msg.From)
				continue
			}
			if msg.PersistentID != "" {
				if err := c.sendSelectiveAck(msg.PersistentID); err != nil {
					return err
				}
			}
		default:
			c.log.Warn("fcm: unknown tag", "tag", tag)
		}
	}
}

func (c *Conn) heartbeatLoop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.sendHeartbeatPing(); err != nil {
				_ = c.nc.Close() // force the read loop to error out
				return
			}
		}
	}
}

// --- outbound frames ---

func (c *Conn) sendHeartbeatPing() error {
	ping := &HeartbeatPing{LastStreamIDReceived: c.lastStream(), hasLast: true}
	return c.writeDeadlined(tagHeartbeatPing, ping.Marshal())
}

func (c *Conn) sendHeartbeatAck() error {
	ack := &HeartbeatAck{LastStreamIDReceived: c.lastStream(), hasLast: true}
	return c.writeDeadlined(tagHeartbeatAck, ack.Marshal())
}

func (c *Conn) sendSelectiveAck(persistentID string) error {
	sa := SelectiveAck{IDs: []string{persistentID}}
	iq := &IqStanza{
		Type:                 iqTypeSet,
		Extension:            &Extension{ID: extSelectiveAck, Data: sa.marshal()},
		LastStreamIDReceived: c.lastStream(),
		hasLast:              true,
	}
	return c.writeDeadlined(tagIqStanza, iq.Marshal())
}

func (c *Conn) writeDeadlined(tag int, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.nc.SetWriteDeadline(time.Now().Add(writeTimeout))
	return c.writeFrameLocked(tag, payload)
}

// --- stream id bookkeeping ---

func (c *Conn) recvBump() {
	c.smu.Lock()
	c.inStream++
	c.smu.Unlock()
}

func (c *Conn) lastStream() int32 {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.inStream
}

// --- framing ---

func (c *Conn) readFrame() (tag int, payload []byte, err error) {
	if !c.gotVersion {
		v, err := c.br.ReadByte()
		if err != nil {
			return 0, nil, err
		}
		if int(v) < mcsVersion {
			return 0, nil, fmt.Errorf("fcm: unsupported server version %d", v)
		}
		c.gotVersion = true
	}
	t, err := c.br.ReadByte()
	if err != nil {
		return 0, nil, err
	}
	n, err := readUvarint(c.br)
	if err != nil {
		return 0, nil, err
	}
	if n > maxFrameSize {
		return 0, nil, fmt.Errorf("fcm: frame too large (%d bytes)", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(c.br, buf); err != nil {
		return 0, nil, err
	}
	return int(t), buf, nil
}

// writeFrame latches the version byte; callers hold wmu.
func (c *Conn) writeFrame(tag int, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.writeFrameLocked(tag, payload)
}

func (c *Conn) writeFrameLocked(tag int, payload []byte) error {
	var hdr []byte
	if !c.sentVersion {
		hdr = append(hdr, byte(mcsVersion))
		c.sentVersion = true
	}
	hdr = append(hdr, byte(tag))
	hdr = appendUvarint(hdr, uint64(len(payload)))
	if _, err := c.nc.Write(hdr); err != nil {
		return err
	}
	if _, err := c.nc.Write(payload); err != nil {
		return err
	}
	return nil
}

func readUvarint(r *bufio.Reader) (uint64, error) {
	var x uint64
	var s uint
	for n := 0; n < 5; n++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		if b < 0x80 {
			return x | uint64(b)<<s, nil
		}
		x |= uint64(b&0x7f) << s
		s += 7
	}
	return 0, errors.New("fcm: frame length varint too long")
}

func appendUvarint(b []byte, x uint64) []byte {
	for x >= 0x80 {
		b = append(b, byte(x)|0x80)
		x >>= 7
	}
	return append(b, byte(x))
}
