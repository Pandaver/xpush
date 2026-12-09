package server

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/coder/websocket"

	"xpush/server/internal/protocol"
)

func fcmHello(t *testing.T, c *websocket.Conn) {
	t.Helper()
	ack := int64(0)
	sendFrame(t, c, protocol.Request{Type: "hello", Version: 1, Ack: &ack, Caps: []string{"fcm"}})
	read(t, c, "hello_ok")
}

// A normal-priority relay is queued without a wake: it reaches the phone on the
// next connection or together with the device's next heartbeat, never on its own.
func TestDeferredFCMRidesHeartbeat(t *testing.T) {
	f := setup(t, 120)
	ctx := t.Context()
	f.app.db.SetFCMKey(bytes.Repeat([]byte{7}, 32))
	if _, err := f.app.db.SetFCMCreds(ctx, "one", "100", 200, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	m := protocol.Message{Op: "fcm", To: "com.app", MessageID: "m1", Priority: "normal"}
	if _, _, err := f.app.db.EnqueueFCM(ctx, "one", m, "p1", now, now+3600000, 100); err != nil {
		t.Fatal(err)
	}
	idle := make(chan struct{}, 16)
	f.app.deliverIdle = func(string) { idle <- struct{}{} }
	// Queued before the connection: the new session flushes it right after hello.
	c := f.dial(t)
	fcmHello(t, c)
	read(t, c, "fcm_status_res")
	if got := read(t, c, "msg"); got.M.MessageID != "m1" {
		t.Fatalf("connect did not flush: %+v", got)
	}
	sendFrame(t, c, protocol.Request{Type: "ack", Seq: ptr(int64(1))})
	// The delivery loop has sent m1 and found nothing more: it now waits for a wake.
	select {
	case <-idle:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery loop never went idle")
	}
	m.MessageID = "m2"
	if _, _, err := f.app.db.EnqueueFCM(ctx, "one", m, "p2", now+1, now+3600000, 100); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	// Frames on one connection keep their order: a message sent without a wake
	// would already be waiting ahead of the heartbeat reply.
	sendFrame(t, c, protocol.Request{Type: "p"})
	read(t, c, "P")
	if got := read(t, c, "msg"); got.M.MessageID != "m2" {
		t.Fatalf("heartbeat did not flush the deferred message: %+v", got)
	}
}

func ptr[T any](v T) *T { return &v }

// The admin list keeps paused devices (so they can be resumed or cleared),
// and the overview carries the FCM block next to API-only push stats.
func TestAdminFCMListAndOverview(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	ctx := t.Context()
	a.app.db.SetFCMKey(bytes.Repeat([]byte{7}, 32))
	now := time.Now().UnixMilli()
	for _, d := range []string{"one", "two"} {
		if _, err := a.app.db.SetFCMCreds(ctx, d, "1234567", 200, now); err != nil {
			t.Fatal(err)
		}
	}
	m := protocol.Message{Op: "fcm", To: "com.app", MessageID: "m1"}
	if _, _, err := a.app.db.EnqueueFCM(ctx, "one", m, "p1", now, now+3600000, 100); err != nil {
		t.Fatal(err)
	}
	a.call(t, "POST", "/admin/api/fcm/two/disable", "", 200)
	var list struct {
		Available bool `json:"available"`
		Devices   []struct {
			Device  string `json:"device"`
			Enabled bool   `json:"enabled"`
			MCS     string `json:"mcs"`
			Totals  struct {
				Recv int64 `json:"recv"`
			} `json:"totals"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(a.call(t, "GET", "/admin/api/fcm", "", 200).Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if !list.Available || len(list.Devices) != 2 || !list.Devices[0].Enabled || list.Devices[0].Totals.Recv != 1 ||
		list.Devices[1].Enabled || list.Devices[1].MCS != "stopped" {
		t.Fatalf("list = %+v", list)
	}
	var ov struct {
		Stats struct {
			Sent int64 `json:"sent"`
		} `json:"stats"`
		FCM struct {
			Available bool `json:"available"`
			Devices   []any
			Series    []struct {
				Recv int64 `json:"recv"`
			} `json:"series"`
		} `json:"fcm"`
	}
	if err := json.Unmarshal(a.call(t, "GET", "/admin/api/overview", "", 200).Body.Bytes(), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.Stats.Sent != 0 || !ov.FCM.Available || len(ov.FCM.Devices) != 2 || len(ov.FCM.Series) != 24 || ov.FCM.Series[23].Recv != 1 {
		t.Fatalf("overview = %+v", ov)
	}
	errorCode(t, a.call(t, "GET", "/admin/api/history?source=x", "", 400).Body.Bytes(), "invalid_source")
}

// Control frames are answered with their id, and a resume cannot revive a
// takeover whose credential the admin cleared.
func TestFCMControlEchoesIDAndResumeNeedsCreds(t *testing.T) {
	f := setup(t, 120)
	ctx := t.Context()
	f.app.db.SetFCMKey(bytes.Repeat([]byte{7}, 32))
	c := f.dial(t)
	fcmHello(t, c)
	readRaw := func() map[string]any {
		t.Helper()
		var v map[string]any
		if err := protocol.Read(ctx, c, 3*time.Second, &v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	readRaw() // status after hello
	sendFrame(t, c, protocol.Request{Type: "fcm_status", ID: 7})
	if v := readRaw(); v["id"] != float64(7) || v["has_creds"] != false {
		t.Fatalf("status reply = %v", v)
	}
	sendFrame(t, c, protocol.Request{Type: "fcm_creds", AndroidID: "100", SecurityToken: "200", Resume: true, ID: 8})
	if v := readRaw(); v["id"] != float64(8) || v["error"] != "no_creds" || v["enabled"] != false {
		t.Fatalf("resume without creds = %v", v)
	}
	sendFrame(t, c, protocol.Request{Type: "fcm_creds", AndroidID: "100", SecurityToken: "200", ID: 9})
	if v := readRaw(); v["id"] != float64(9) || v["enabled"] != true {
		t.Fatalf("enable = %v", v)
	}
	sendFrame(t, c, protocol.Request{Type: "fcm_disable", ID: 10})
	if v := readRaw(); v["id"] != float64(10) || v["enabled"] != false || v["has_creds"] != true {
		t.Fatalf("disable = %v", v)
	}
	sendFrame(t, c, protocol.Request{Type: "fcm_creds", AndroidID: "100", SecurityToken: "200", Refresh: true, ID: 11})
	if v := readRaw(); v["error"] != "not_enabled" || v["enabled"] != false {
		t.Fatalf("refresh while paused = %v", v)
	}
	sendFrame(t, c, protocol.Request{Type: "fcm_creds", AndroidID: "100", SecurityToken: "200", Resume: true, ID: 12})
	if v := readRaw(); v["id"] != float64(12) || v["enabled"] != true {
		t.Fatalf("resume = %v", v)
	}
}

// A relay health change reaches the live session as an unsolicited status frame:
// at once for an admin action, otherwise with the device's next heartbeat.
func TestPushFCMStatusReachesSession(t *testing.T) {
	f := setup(t, 120)
	ctx := t.Context()
	f.app.db.SetFCMKey(bytes.Repeat([]byte{7}, 32))
	if _, err := f.app.db.SetFCMCreds(ctx, "one", "100", 200, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	idle := make(chan struct{}, 16)
	f.app.deliverIdle = func(string) { idle <- struct{}{} }
	c := f.dial(t)
	fcmHello(t, c)
	read(t, c, "fcm_status_res")
	select {
	case <-idle:
	case <-time.After(3 * time.Second):
		t.Fatal("delivery loop never went idle")
	}
	f.app.pushFCMStatus("one", false)
	time.Sleep(300 * time.Millisecond)
	// Frames keep their order: a status sent without a heartbeat would already
	// be waiting ahead of the heartbeat reply.
	sendFrame(t, c, protocol.Request{Type: "p"})
	read(t, c, "P")
	var v map[string]any
	if err := protocol.Read(ctx, c, 3*time.Second, &v); err != nil {
		t.Fatal(err)
	}
	if v["t"] != "fcm_status_res" || v["id"] != nil || v["enabled"] != true {
		t.Fatalf("pushed status = %v", v)
	}
	if _, ok := v["mcs_down_ms"]; !ok {
		t.Fatalf("pushed status lacks mcs_down_ms: %v", v)
	}
}

func TestAdminFCMActionPushesStatusAtOnce(t *testing.T) {
	f := setup(t, 120)
	ctx := t.Context()
	f.app.db.SetFCMKey(bytes.Repeat([]byte{7}, 32))
	if _, err := f.app.db.SetFCMCreds(ctx, "one", "100", 200, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	c := f.dial(t)
	fcmHello(t, c)
	var v map[string]any
	if err := protocol.Read(ctx, c, 3*time.Second, &v); err != nil {
		t.Fatal(err)
	}
	f.app.pushFCMStatus("one", true)
	v = nil
	if err := protocol.Read(ctx, c, 3*time.Second, &v); err != nil || v["t"] != "fcm_status_res" {
		t.Fatalf("pushed status = %v, %v", v, err)
	}
}
