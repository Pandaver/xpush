package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"xpush/server/internal/config"
	"xpush/server/internal/protocol"
	"xpush/server/internal/store"
)

type fixture struct {
	app               *Server
	http              *httptest.Server
	api, device, api2 string
	logs              *logBuffer
}

type logBuffer struct {
	sync.Mutex
	buf bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) { l.Lock(); defer l.Unlock(); return l.buf.Write(p) }
func (l *logBuffer) String() string              { l.Lock(); defer l.Unlock(); return l.buf.String() }

func token() string { var b [32]byte; rand.Read(b[:]); return hex.EncodeToString(b[:]) }

func setup(t *testing.T, rate int) *fixture {
	t.Helper()
	return setupWithHash(t, rate, "")
}

func setupWithHash(t *testing.T, rate int, hash string) *fixture {
	t.Helper()
	f := &fixture{api: token(), api2: token(), device: token(), logs: &logBuffer{}}
	db, err := store.Open(filepath.Join(t.TempDir(), "xpush.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	c := config.Config{AdminPasswordHash: hash, RateLimit: rate, QueueLimit: 1000, API: []config.Credential{{Name: "first", Token: f.api}, {Name: "second", Token: f.api2}}, Devices: []config.Device{{ID: "one", Token: f.device}, {ID: "two", Token: token()}}}
	f.app, err = New(db, c, slog.New(slog.NewJSONHandler(f.logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	f.app.dialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("probe connection refused")
	}
	f.http = httptest.NewServer(f.app)
	t.Cleanup(f.app.WaitConnections)
	t.Cleanup(f.http.Close)
	return f
}

func (f *fixture) request(t *testing.T, method, path, auth, kind string, body []byte, status int) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, f.http.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	req.Header.Set("Content-Type", kind)
	resp, err := f.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != status {
		t.Fatalf("%s: status %d, want %d, response %s, err %v", path, resp.StatusCode, status, data, err)
	}
	return data
}

func (f *fixture) json(t *testing.T, path string, v any, status int) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return f.request(t, "POST", path, f.api, "application/json", b, status)
}

func (f *fixture) dial(t *testing.T) *websocket.Conn {
	t.Helper()
	c, _, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(f.http.URL, "http")+"/ws", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + f.device}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.CloseNow() })
	return c
}

func sendFrame(t *testing.T, c *websocket.Conn, v any) {
	t.Helper()
	if err := protocol.Write(t.Context(), c, v); err != nil {
		t.Fatal(err)
	}
}

type frame struct {
	protocol.Response
	Seq int64            `json:"seq"`
	TS  int64            `json:"ts"`
	M   protocol.Message `json:"m"`
}

func read(t *testing.T, c *websocket.Conn, kind string) frame {
	t.Helper()
	var v frame
	if err := protocol.Read(t.Context(), c, 3*time.Second, &v); err != nil || v.Type != kind {
		t.Fatalf("want %s, got %+v: %v", kind, v, err)
	}
	return v
}

func hello(t *testing.T, c *websocket.Conn, epoch string, ack int64) string {
	t.Helper()
	sendFrame(t, c, protocol.Request{Type: "hello", Version: 1, Epoch: epoch, Ack: &ack})
	return read(t, c, "hello_ok").Epoch
}
func beat(t *testing.T, c *websocket.Conn) {
	t.Helper()
	sendFrame(t, c, protocol.Request{Type: "p"})
	read(t, c, "P")
}

func pngBytes(t *testing.T, width, height int) []byte {
	t.Helper()
	im := image.NewRGBA(image.Rect(0, 0, width, height))
	im.Set(0, 0, color.Opaque)
	var b bytes.Buffer
	if err := png.Encode(&b, im); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestEndToEnd(t *testing.T) {
	f := setup(t, 120)
	pic := pngBytes(t, 12, 13)
	sum := sha256.Sum256(pic)
	sha := hex.EncodeToString(sum[:])
	if data := f.request(t, "PUT", "/api/icons/app", f.api, "image/png", pic, 200); !bytes.Contains(data, []byte(sha)) {
		t.Fatal(string(data))
	}
	form := url.Values{"to": {"com.example"}, "title": {"标题"}, "body": {"private message, never logged"}, "icon": {"app"}, "small_icon": {"app"}, "device": {"one"}, "collapse_id": {"thread"}, "user_id": {"999"}}
	data := f.request(t, "POST", "/api/send", f.api, "application/x-www-form-urlencoded", []byte(form.Encode()), 200)
	var receipt store.Receipt
	if err := json.Unmarshal(data, &receipt); err != nil || len(receipt.ID) != 36 || receipt.Seqs["one"] != 1 || len(receipt.Seqs) != 1 {
		t.Fatal(string(data), err)
	}
	f.request(t, "PUT", "/api/icons/app", f.api, "image/png", pngBytes(t, 2, 2), 200)
	c := f.dial(t)
	epoch := hello(t, c, "previous-database", 999)
	msg := read(t, c, "msg")
	if epoch != f.app.db.Epoch || msg.Seq != 1 || msg.TS == 0 || msg.M.Op != "post" || msg.M.Body != form.Get("body") || msg.M.UserID != 999 || msg.M.Channel != "推送" || msg.M.Importance != "high" || msg.M.IconSHA != sha || msg.M.SmallIconSHA != sha {
		t.Fatal(msg, epoch)
	}
	sendFrame(t, c, protocol.Request{Type: "icon", SHA: sha})
	if icon := read(t, c, "icon"); icon.SHA != sha || !bytes.Equal(icon.PNG, pic) {
		t.Fatal(icon)
	}
	missing := strings.Repeat("0", 64)
	sendFrame(t, c, protocol.Request{Type: "icon", SHA: missing})
	if icon := read(t, c, "icon"); icon.SHA != missing || icon.Error != "not_found" {
		t.Fatal(icon)
	}
	sendFrame(t, c, protocol.Request{Type: "ack", Seq: &msg.Seq})
	beat(t, c)
	f.json(t, "/api/cancel", map[string]any{"to": "com.example", "collapse_id": "thread", "user_id": 999, "device": "one"}, 200)
	msg = read(t, c, "msg")
	if msg.Seq != 2 || msg.M.Op != "cancel" || msg.M.To != "com.example" || msg.M.CollapseID != "thread" || msg.M.UserID != 999 {
		t.Fatal(msg)
	}
	sendFrame(t, c, protocol.Request{Type: "ack", Seq: &msg.Seq, Error: "no_package"})
	beat(t, c)
	data = f.request(t, "GET", "/api/devices", f.api, "", nil, 200)
	var devices struct{ Devices []store.DeviceStatus }
	if err := json.Unmarshal(data, &devices); err != nil || len(devices.Devices) != 2 {
		t.Fatal(string(data), err)
	}
	d := devices.Devices[0]
	if !d.Online || d.ConnectedSince == nil || d.LastHeartbeat == nil || d.Heartbeats != 2 || d.AvgInterval == nil || d.Pending != 0 || devices.Devices[1].Online {
		t.Fatal(devices)
	}
	data = f.request(t, "GET", "/api/stats", f.api, "", nil, 200)
	var stats store.Stats
	if err := json.Unmarshal(data, &stats); err != nil || stats.Sent != 2 || stats.Delivered != 1 || stats.Failures["no_package"] != 1 || stats.Latency.P95 == nil {
		t.Fatal(string(data), err)
	}
	c.CloseNow()
	eventually(t, func() bool { return strings.Contains(f.logs.String(), "disconnected") })
	logs := f.logs.String()
	if strings.Contains(logs, form.Get("body")) || strings.Contains(logs, form.Get("title")) || strings.Contains(logs, f.api) || strings.Contains(logs, f.device) {
		t.Fatal("private data appeared in logs")
	}
	for _, field := range []string{"since_activity_ms", "duration_ms", "enqueued", "dispatched", "ack", "no_package"} {
		if !strings.Contains(logs, field) {
			t.Fatal("missing log field", field)
		}
	}
}

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition timed out")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReplacementAndOrderedReplay(t *testing.T) {
	f := setup(t, 120)
	slow := f.dial(t)
	// Wait until the older, incomplete handshake has a connection ID.
	eventually(t, func() bool { sl := f.app.slot("one", false); return sl != nil && sl.nextID.Load() == 1 })
	old := f.dial(t)
	epoch := hello(t, old, "", 0)
	for i := 0; i < 4; i++ {
		f.json(t, "/api/send", map[string]string{"to": "com.example", "title": fmt.Sprint(i), "device": "one"}, 200)
		got := read(t, old, "msg")
		if got.Seq != int64(i+1) {
			t.Fatal(got)
		}
	}
	fresh := f.dial(t)
	if hello(t, fresh, epoch, 1) != epoch {
		t.Fatal("epoch changed")
	}
	var raw any
	if err := protocol.Read(t.Context(), old, time.Second, &raw); err == nil {
		t.Fatal("old connection still active")
	}
	sendFrame(t, slow, map[string]any{"t": "hello", "v": 1, "ack": 4})
	if err := protocol.Read(t.Context(), slow, time.Second, &raw); err == nil {
		t.Fatal("late hello displaced newer session")
	}
	for seq := int64(2); seq <= 4; seq++ {
		if m := read(t, fresh, "msg"); m.Seq != seq {
			t.Fatal(m)
		}
	}
	f.json(t, "/api/send", map[string]string{"to": "com.example", "title": "broadcast"}, 200)
	if m := read(t, fresh, "msg"); m.Seq != 5 {
		t.Fatal(m)
	}
	fresh.CloseNow()
	// Empty epoch accepts a cumulative hello ack, as specified.
	next := f.dial(t)
	hello(t, next, "", 4)
	if m := read(t, next, "msg"); m.Seq != 5 {
		t.Fatal(m)
	}
}

func TestAuthRateLimitAndExpiry(t *testing.T) {
	f := setup(t, 2)
	f.request(t, "GET", "/healthz", "", "", nil, 200)
	for _, route := range []string{"send", "cancel", "icons/x", "devices", "stats", "missing"} {
		f.request(t, "GET", "/api/"+route+"?token="+f.api, "", "", nil, 401)
	}
	f.request(t, "GET", "/ws?token="+f.device, "", "", nil, 401)
	f.request(t, "GET", "/ws", f.api, "", nil, 401)
	f.request(t, "GET", "/api/devices", f.device, "", nil, 401)
	f.request(t, "GET", "/api/devices", f.api, "", nil, 200)
	f.request(t, "GET", "/api/stats", f.api, "", nil, 200)
	f.request(t, "GET", "/api/stats", f.api, "", nil, 429)
	f.request(t, "GET", "/api/stats", f.api2, "", nil, 200)
	t0 := time.Now()
	if !f.app.allow(-1, t0) || !f.app.allow(-1, t0.Add(time.Second)) || f.app.allow(-1, t0.Add(59*time.Second)) || !f.app.allow(-1, t0.Add(time.Minute)) || f.app.allow(-1, t0.Add(time.Minute)) {
		t.Fatal("rolling minute limit")
	}
}

type observedConn struct {
	net.Conn
	received *atomic.Int64
}

func (c observedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.received.Add(int64(n))
	return n, err
}

func TestIdleWireAndCompression(t *testing.T) {
	f := setup(t, 120)
	var received atomic.Int64
	client := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := new(net.Dialer).DialContext(ctx, network, addr)
		return observedConn{conn, &received}, err
	}}}
	c, resp, err := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(f.http.URL, "http")+"/ws", &websocket.DialOptions{
		HTTPClient: client, CompressionMode: websocket.CompressionContextTakeover, HTTPHeader: http.Header{"Authorization": {"Bearer " + f.device}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if got := resp.Header.Get("Sec-WebSocket-Extensions"); got != "" {
		t.Fatal(got)
	}
	hello(t, c, "", 0)
	before := received.Load()
	var v frame
	err = protocol.Read(t.Context(), c, 150*time.Millisecond, &v)
	if err == nil || received.Load() != before {
		t.Fatal("idle server sent bytes", err, received.Load()-before)
	}
}
