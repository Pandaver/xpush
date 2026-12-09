package fcm

import (
	"bytes"
	"io"
	"log/slog"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"xpush/server/internal/store"
)

func TestHandleWakesOnlyForUrgentMessages(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "fcm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.SetFCMKey(bytes.Repeat([]byte{7}, 32))
	if _, err := st.SetFCMCreds(ctx, "dev", "100", 200, 0); err != nil {
		t.Fatal(err)
	}
	if err := st.SetFCMAllow(ctx, "dev", "com.all", true, true); err != nil {
		t.Fatal(err)
	}
	if err := st.SetFCMAllow(ctx, "dev", "com.off", false, false); err != nil {
		t.Fatal(err)
	}
	wakes := 0
	m := NewManager(st, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), func(string) { wakes++ })
	h := &deviceHandler{m: m, device: "dev"}
	msg := func(pkg, id, priority string) *DataMessageStanza {
		return &DataMessageStanza{Category: pkg, PersistentID: id, AppData: []AppData{{"google.delivered_priority", priority}}}
	}
	for _, c := range []struct {
		m         *DataMessageStanza
		wake      bool
		queuedNow int
	}{
		{msg("com.app", "1", "normal"), false, 1}, // default: queued, rides the next heartbeat
		{msg("com.app", "2", "high"), true, 2},    // default: queued and woken
		{msg("com.all", "3", "normal"), true, 3},  // all priorities: woken
		{msg("com.off", "4", "high"), false, 3},   // not relayed at all
	} {
		before := wakes
		if err := h.Handle(c.m); err != nil {
			t.Fatal(err)
		}
		if (wakes > before) != c.wake {
			t.Fatalf("%s/%s: woke=%v want %v", c.m.Category, c.m.PersistentID, wakes > before, c.wake)
		}
		stats, err := st.FCMStats(ctx, "dev", time.Now().UnixMilli())
		if err != nil {
			t.Fatal(err)
		}
		var recv int64
		for _, s := range stats {
			recv += s.Recv
		}
		if recv != int64(c.queuedNow) {
			t.Fatalf("after %s: recv=%d want %d", c.m.PersistentID, recv, c.queuedNow)
		}
	}
}

// GMS's own messages (Find My Device, sign-in prompts) are relayed so the phone
// can inject them into GMS; other system packages are still consumed silently.
func TestHandleRelaysGMSButDropsSystemPackages(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(filepath.Join(t.TempDir(), "fcm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	st.SetFCMKey(bytes.Repeat([]byte{7}, 32))
	if _, err := st.SetFCMCreds(ctx, "dev", "100", 200, 0); err != nil {
		t.Fatal(err)
	}
	wakes := 0
	m := NewManager(st, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), func(string) { wakes++ })
	h := &deviceHandler{m: m, device: "dev"}
	gms := &DataMessageStanza{Category: "com.google.android.gms", From: "745476177629", PersistentID: "g1",
		Token: "SITREP", AppData: []AppData{{"gcms", "mdm.services"}, {"rp", "x"}}}
	for _, c := range []*DataMessageStanza{
		gms,
		{Category: "com.google.android.gsf", PersistentID: "s1"},
		{Category: "android", PersistentID: "s2"},
		{Category: "", PersistentID: "s3"},
	} {
		if err := h.Handle(c); err != nil {
			t.Fatal(err)
		}
	}
	if wakes != 1 {
		t.Fatalf("wakes = %d, want 1 (the GMS message, which carries no priority)", wakes)
	}
	stats, err := st.FCMStats(ctx, "dev", time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 || stats[0].Pkg != "com.google.android.gms" || stats[0].Recv != 1 {
		t.Fatalf("stats = %+v", stats)
	}
}

// The phone is told when a worker first connects and when it reconnects after a
// notified outage, not on every reconnect.
func TestOnConnectedNotifiesPhone(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "fcm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	var called atomic.Int32
	m := NewManager(st, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	m.OnState = func(string) { called.Add(1) }
	settle := func(want int32) {
		t.Helper()
		time.Sleep(50 * time.Millisecond) // OnState runs on its own goroutine
		if n := called.Load(); n != want {
			t.Fatalf("OnState called %d times, want %d", n, want)
		}
	}
	h := &deviceHandler{m: m, device: "dev"} // no outage tracking: tolerated
	h.OnConnected(&LoginResponse{})
	if s := m.Status("dev"); s.MCS != "connected" || s.DownSince != 0 {
		t.Fatalf("state = %+v", s)
	}
	settle(1) // first connect of this worker
	h.down.since = 1
	h.OnConnected(&LoginResponse{})
	settle(1) // a quick reconnect is not worth telling
	h.down.since, h.down.notified = 1, true
	h.OnConnected(&LoginResponse{})
	settle(2) // back after a notified outage
}

// A replaced worker's late state write is ignored.
func TestStaleWorkerCannotOverwriteState(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "fcm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	m := NewManager(st, Config{}, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	m.gens["dev"] = 2
	m.setState("dev", 1, State{MCS: "stopped"})
	m.setState("dev", 2, State{MCS: "connected"})
	m.setState("dev", 1, State{MCS: "stopped"})
	if s := m.Status("dev"); s.MCS != "connected" {
		t.Fatalf("state = %+v", s)
	}
}
