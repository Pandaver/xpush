package store

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"xpush/server/internal/protocol"
)

func newFCMStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "fcm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	s.SetFCMKey(bytes.Repeat([]byte{0x7}, 32))
	return s
}

func TestFCMCredsRoundtrip(t *testing.T) {
	ctx := t.Context()
	s := newFCMStore(t)
	gen, err := s.SetFCMCreds(ctx, "dev", "3605101243397918108", 9876543210, 1000)
	if err != nil || gen != 1 {
		t.Fatalf("set creds: gen=%d err=%v", gen, err)
	}
	aid, tok, g, err := s.FCMCreds(ctx, "dev")
	if err != nil || aid != "3605101243397918108" || tok != 9876543210 || g != 1 {
		t.Fatalf("roundtrip: aid=%q tok=%d g=%d err=%v", aid, tok, g, err)
	}
	// Re-setting bumps the generation (replaces an older credential epoch).
	if gen, err := s.SetFCMCreds(ctx, "dev", "3605101243397918108", 111, 2000); err != nil || gen != 2 {
		t.Fatalf("regen: gen=%d err=%v", gen, err)
	}

	// A store opened with a different key cannot decrypt (AES-GCM auth fails).
	s2 := &Store{db: s.db}
	s2.SetFCMKey(bytes.Repeat([]byte{0x9}, 32))
	if _, _, _, err := s2.FCMCreds(ctx, "dev"); err == nil {
		t.Fatal("expected decryption failure with wrong key")
	}
}

func TestFCMCredsNoKey(t *testing.T) {
	ctx := t.Context()
	s, err := Open(filepath.Join(t.TempDir(), "fcm.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.FCMEnabled() {
		t.Fatal("FCM should be disabled without a key")
	}
	if _, err := s.SetFCMCreds(ctx, "dev", "1", 2, 0); err != ErrFCMUnavailable {
		t.Fatalf("expected ErrFCMUnavailable, got %v", err)
	}
}

func TestEnqueueFCM(t *testing.T) {
	ctx := t.Context()
	s := newFCMStore(t)
	if _, err := s.SetFCMCreds(ctx, "dev", "100", 200, 0); err != nil {
		t.Fatal(err)
	}
	m := protocol.Message{Op: "fcm", To: "com.booking", MessageID: "m1", From: "s", Data: map[string]string{"k": "v"}}
	seq, dup, err := s.EnqueueFCM(ctx, "dev", m, "p1", 1000, 1000+3600000, 100)
	if err != nil || dup || seq != 1 {
		t.Fatalf("enqueue: seq=%d dup=%v err=%v", seq, dup, err)
	}
	// Deduplication: same persistent id is reported as duplicate, no new row.
	seq2, dup2, err := s.EnqueueFCM(ctx, "dev", m, "p1", 1000, 1000+3600000, 100)
	if err != nil || !dup2 || seq2 != 0 {
		t.Fatalf("dedup: seq=%d dup=%v err=%v", seq2, dup2, err)
	}
	// Delivery reuses the normal queue path.
	d, _, err := s.Next(ctx, "dev", 0, 2000)
	if err != nil {
		t.Fatal(err)
	}
	var got protocol.Message
	if json.Unmarshal(d.Message, &got) != nil || got.Op != "fcm" || got.To != "com.booking" || got.Data["k"] != "v" {
		t.Fatalf("delivered message wrong: %+v", got)
	}
	if n := countQueue(t, s, "dev"); n != 1 {
		t.Fatalf("queue rows = %d, want 1", n)
	}
}

func TestEnqueueFCMCollapse(t *testing.T) {
	ctx := t.Context()
	s := newFCMStore(t)
	if _, err := s.SetFCMCreds(ctx, "dev", "100", 200, 0); err != nil {
		t.Fatal(err)
	}
	m := protocol.Message{Op: "fcm", To: "com.x", CollapseID: "chat", MessageID: "a"}
	if _, _, err := s.EnqueueFCM(ctx, "dev", m, "p1", 1000, 1000+3600000, 100); err != nil {
		t.Fatal(err)
	}
	m.MessageID = "b"
	if _, _, err := s.EnqueueFCM(ctx, "dev", m, "p2", 1001, 1001+3600000, 100); err != nil {
		t.Fatal(err)
	}
	// Same collapse key leaves only the newest message queued.
	if n := countQueue(t, s, "dev"); n != 1 {
		t.Fatalf("after collapse queue rows = %d, want 1", n)
	}
}

func TestFCMAllowDefault(t *testing.T) {
	ctx := t.Context()
	s := newFCMStore(t)
	allowed, allPri, err := s.FCMAllowed(ctx, "dev", "com.anything")
	if err != nil || !allowed || allPri {
		t.Fatalf("default allow: allowed=%v allPri=%v err=%v", allowed, allPri, err)
	}
	if err := s.SetFCMAllow(ctx, "dev", "com.blocked", false, false); err != nil {
		t.Fatal(err)
	}
	if allowed, _, _ := s.FCMAllowed(ctx, "dev", "com.blocked"); allowed {
		t.Fatal("blocked package should not be allowed")
	}
}

func countQueue(t *testing.T, s *Store, device string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM queue WHERE device=?", device).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestFCMAckStatsAndAPIOnlyViews(t *testing.T) {
	ctx := t.Context()
	s := newFCMStore(t)
	now := time.Now()
	ms := now.UnixMilli()
	if err := s.CreateDevice(ctx, "dev", "", NewSecret(), ms); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFCMCreds(ctx, "dev", "100", 200, ms); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"p1", "p2"} {
		m := protocol.Message{Op: "fcm", To: "com.relay", MessageID: id}
		if seq, _, err := s.EnqueueFCM(ctx, "dev", m, id, ms+int64(i), ms+3600000, 100); err != nil || seq != int64(i+1) {
			t.Fatalf("enqueue fcm %d: seq=%d err=%v", i, seq, err)
		}
	}
	if _, err := s.Enqueue(ctx, "dev", 0, protocol.Message{To: "com.api", Title: "t"}, "", "", ms+2, ms+3600000, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ack(ctx, "dev", 1, "", ms+10); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ack(ctx, "dev", 2, "no_receiver", ms+20); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ack(ctx, "dev", 3, "", ms+30); err != nil {
		t.Fatal(err)
	}
	stats, err := s.FCMStats(ctx, "dev", ms+40)
	if err != nil || len(stats) != 1 || stats[0].Recv != 2 || stats[0].Delivered != 1 || stats[0].Failed != 1 {
		t.Fatalf("fcm stats = %+v err=%v", stats, err)
	}
	totals, err := s.FCMDeviceTotals(ctx, ms+40)
	if err != nil || totals["dev"] != (FCMTotals{Recv: 2, Delivered: 1, Failed: 1}) {
		t.Fatalf("totals = %+v err=%v", totals, err)
	}
	// Overview stats count API pushes only: one sent, one delivered, no failures.
	st, err := s.Stats(ctx, now.Add(time.Second))
	if err != nil || st.Sent != 1 || st.Delivered != 1 || len(st.Failures) != 0 {
		t.Fatalf("api stats = %+v err=%v", st, err)
	}
	hours, recent, _, err := s.History(ctx, now.Add(time.Second))
	if err != nil || len(recent) != 1 || recent[0].Seq != 3 || sumSent(hours) != 1 {
		t.Fatalf("overview history: recent=%+v sent=%d err=%v", recent, sumSent(hours), err)
	}
	for source, want := range map[string]int64{"": 3, "api": 1, "fcm": 2} {
		page, err := s.ListHistory(ctx, now.Add(time.Second), HistoryFilter{Source: source}, 1, 20)
		if err != nil || page.Total != want {
			t.Fatalf("source %q: total=%d want %d err=%v", source, page.Total, want, err)
		}
		if source == "fcm" {
			for _, r := range page.Items {
				if r.Token != nil {
					t.Fatalf("relayed row labelled with token %q", *r.Token)
				}
			}
		}
	}
	series, err := s.FCMSeries(ctx, ms/3600000*3600000-23*3600000)
	if err != nil || series[23].Recv != 2 || series[23].Delivered != 1 {
		t.Fatalf("series last bucket = %+v err=%v", series[23], err)
	}
}

func sumSent(hours [24]Hour) (n int64) {
	for _, h := range hours {
		n += h.Sent
	}
	return
}

func TestListFCMDevicesIncludesPaused(t *testing.T) {
	ctx := t.Context()
	s := newFCMStore(t)
	for _, d := range []string{"a", "b"} {
		if _, err := s.SetFCMCreds(ctx, d, "100", 200, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetFCMEnabled(ctx, "b", false, 1); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListFCMDevices(ctx)
	if err != nil || len(list) != 2 || !list[0].Enabled || list[1].Enabled || !list[1].HasCreds {
		t.Fatalf("list = %+v err=%v", list, err)
	}
	enabled, err := s.ListFCMEnabled(ctx)
	if err != nil || len(enabled) != 1 || enabled[0].Device != "a" {
		t.Fatalf("enabled = %+v err=%v", enabled, err)
	}
}

// A module without the fcm capability never receives relayed rows; acknowledging a
// later push confirms them as not delivered instead of counting them as delivered.
func TestSkippedFCMRowsAreNotDelivered(t *testing.T) {
	ctx := t.Context()
	s := newFCMStore(t)
	now := time.Now()
	ms := now.UnixMilli()
	if err := s.CreateDevice(ctx, "dev", "", NewSecret(), ms); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFCMCreds(ctx, "dev", "100", 200, ms); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnqueueFCM(ctx, "dev", protocol.Message{Op: "fcm", To: "com.relay"}, "p1", ms, ms+3600000, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(ctx, "dev", 0, protocol.Message{To: "com.api", Title: "t"}, "", "", ms+1, ms+3600000, 100); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.MarkDispatched(ctx, "dev", 2, ms+2); err != nil || !ok {
		t.Fatalf("mark: %v %v", ok, err)
	}
	if _, err := s.Ack(ctx, "dev", 2, "", ms+3); err != nil {
		t.Fatal(err)
	}
	stats, err := s.FCMStats(ctx, "dev", ms+10)
	if err != nil || len(stats) != 1 || stats[0].Delivered != 0 || stats[0].Failed != 1 {
		t.Fatalf("stats = %+v err=%v", stats, err)
	}
	page, err := s.ListHistory(ctx, now.Add(time.Second), HistoryFilter{Source: "fcm"}, 1, 20)
	if err != nil || len(page.Items) != 1 || page.Items[0].Result != "fcm_unsupported" {
		t.Fatalf("history = %+v err=%v", page.Items, err)
	}
}

func TestRefreshNeedsRunningTakeover(t *testing.T) {
	ctx := t.Context()
	s := newFCMStore(t)
	for _, running := range []bool{true, false} {
		if _, err := s.UpdateFCMCreds(ctx, "dev", "100", 200, 1, running); err != ErrFCMNotEnabled {
			t.Fatalf("update without creds (running=%v): %v", running, err)
		}
	}
	if _, err := s.SetFCMCreds(ctx, "dev", "100", 200, 1); err != nil {
		t.Fatal(err)
	}
	if gen, err := s.UpdateFCMCreds(ctx, "dev", "100", 201, 2, true); err != nil || gen != 2 {
		t.Fatalf("refresh running: gen=%d err=%v", gen, err)
	}
	if err := s.SetFCMEnabled(ctx, "dev", false, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateFCMCreds(ctx, "dev", "100", 202, 4, true); err != ErrFCMNotEnabled {
		t.Fatalf("refresh paused: %v", err)
	}
	if d, _ := s.GetFCMDevice(ctx, "dev"); d.Enabled {
		t.Fatal("refresh re-enabled a paused takeover")
	}
	if _, err := s.UpdateFCMCreds(ctx, "dev", "100", 203, 5, false); err != nil {
		t.Fatalf("resume paused: %v", err)
	}
	if d, _ := s.GetFCMDevice(ctx, "dev"); !d.Enabled {
		t.Fatal("resume did not switch the takeover on")
	}
	if err := s.DeleteFCM(ctx, "dev"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateFCMCreds(ctx, "dev", "100", 204, 6, false); err != ErrFCMNotEnabled {
		t.Fatalf("resume after clear: %v", err)
	}
}

// A row skipped for an incapable session and later delivered to a capable one
// counts as delivered, not as unsupported.
func TestSkippedThenRedeliveredFCMRow(t *testing.T) {
	ctx := t.Context()
	s := newFCMStore(t)
	ms := time.Now().UnixMilli()
	if err := s.CreateDevice(ctx, "dev", "", NewSecret(), ms); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetFCMCreds(ctx, "dev", "100", 200, ms); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.EnqueueFCM(ctx, "dev", protocol.Message{Op: "fcm", To: "com.relay"}, "p1", ms, ms+3600000, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(ctx, "dev", 0, protocol.Message{To: "com.api", Title: "t"}, "", "", ms+1, ms+3600000, 100); err != nil {
		t.Fatal(err)
	}
	// Dispatched once, then skipped by an old module, then sent again to a capable one.
	for _, step := range []func() error{
		func() error { _, err := s.MarkDispatched(ctx, "dev", 1, ms+2); return err },
		func() error { return s.MarkFCMSkipped(ctx, "dev", 1) },
		func() error { _, err := s.MarkDispatched(ctx, "dev", 1, ms+3); return err },
		func() error { _, err := s.MarkDispatched(ctx, "dev", 2, ms+3); return err },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Ack(ctx, "dev", 2, "", ms+4); err != nil {
		t.Fatal(err)
	}
	stats, err := s.FCMStats(ctx, "dev", ms+10)
	if err != nil || len(stats) != 1 || stats[0].Delivered != 1 || stats[0].Failed != 0 {
		t.Fatalf("stats = %+v err=%v", stats, err)
	}
}
