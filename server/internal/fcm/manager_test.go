package fcm

import (
	"bytes"
	"io"
	"log/slog"
	"path/filepath"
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
