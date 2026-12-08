package store

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"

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
