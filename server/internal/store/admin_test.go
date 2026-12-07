package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xpush/server/internal/config"
	"xpush/server/internal/protocol"
)

func TestMigrateExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = old.Exec(schema + `INSERT INTO meta VALUES('epoch','old');
 INSERT INTO history(device,seq,ts) VALUES('a',1,1);
 INSERT INTO queue VALUES('a',1,1,999,'com.app','','{}');
 ALTER TABLE history ADD COLUMN pkg TEXT; PRAGMA user_version=1;`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	s := openStore(t, path)
	if s.Epoch != "old" {
		t.Fatal("epoch lost")
	}
	var version, n int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 6 {
		t.Fatal(version, err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM history JOIN queue USING(device,seq) WHERE history.pkg IS NULL AND history.token_id IS NULL AND queue.token_id IS NULL").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err = s.db.Exec("PRAGMA user_version=7"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if db, err := Open(path); err == nil {
		db.Close()
		t.Fatal("opened future database version")
	}
}

func TestImportCredentials(t *testing.T) {
	s := openStore(t, ":memory:")
	ctx := t.Context()
	name := strings.Repeat("界", 41)
	base := strings.Repeat("界", 40)
	if _, err := s.CreateToken(ctx, TokenPatch{Name: &base}, NewSecret(), 0); err != nil {
		t.Fatal(err)
	}
	secret := NewSecret()
	cfg := config.Config{API: []config.Credential{{Name: name, Token: secret}}, Devices: []config.Device{{ID: "old id!", Token: NewSecret()}}}
	var logs strings.Builder
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	for range 2 {
		if err := s.Import(ctx, cfg, logger); err != nil {
			t.Fatal(err)
		}
	}
	ts, err := s.Tokens(ctx, 0, time.Now())
	if err != nil || len(ts) != 2 || ts[0].Name != strings.Repeat("界", 38)+"-2" || ts[0].Source != "config" {
		t.Fatal(ts, err)
	}
	if err := s.RevokeToken(ctx, ts[0].ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeDevice(ctx, "old id!", 1); err != nil {
		t.Fatal(err)
	}
	if err := s.Import(ctx, cfg, logger); err != nil {
		t.Fatal(err)
	}
	creds, err := s.Credentials(ctx, 2)
	if err != nil || len(creds.API) != 1 || len(creds.Devices) != 0 {
		t.Fatal("revived credentials", err)
	}
	if err := s.ResetDevice(ctx, "old id!", NewSecret()); err != nil {
		t.Fatal(err)
	}
	if err := s.Import(ctx, cfg, logger); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "config_device_ignored") || strings.Contains(logs.String(), secret) || strings.Contains(logs.String(), cfg.Devices[0].Token) {
		t.Fatal("incorrect import logs")
	}
}

func TestHistoryBucketsAndAttribution(t *testing.T) {
	s := openStore(t, ":memory:")
	ctx := t.Context()
	now := time.Date(2026, 12, 4, 10, 15, 0, 0, time.UTC)
	hour := now.Truncate(time.Hour).UnixMilli()
	start := hour - 23*time.Hour.Milliseconds()
	var sender = "issuer"
	id, err := s.CreateToken(ctx, TokenPatch{Name: &sender}, NewSecret(), start)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateDevice(ctx, "a", "", NewSecret(), start); err != nil {
		t.Fatal(err)
	}
	m := protocol.Message{To: "com.example"}
	times := []int64{start - 1, start, hour, hour}
	for i, ts := range times {
		expires := now.Add(time.Hour).UnixMilli()
		if i == 3 {
			expires = now.UnixMilli()
		}
		tokenID := id
		if i == 3 {
			tokenID = 0
		}
		if _, err := s.Enqueue(ctx, "a", tokenID, m, "", "", ts, expires, 10); err != nil {
			t.Fatal(err)
		}
	}
	// Recover the original sender and package from the queue after retention.
	if _, err := s.db.Exec("DELETE FROM history WHERE seq=1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ack(ctx, "a", 1, "failure", hour); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ack(ctx, "a", 2, "", hour+1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE history SET result=NULL WHERE seq=2"); err != nil {
		t.Fatal(err)
	}
	stats, err := s.Stats(ctx, now)
	if err != nil || stats.Delivered != 1 || stats.Latency.Max == nil {
		t.Fatal(stats, err)
	}
	hours, events, size, err := s.History(ctx, now)
	if err != nil || size <= 0 || len(events) != 4 || hours[0] != (Hour{T: start, Sent: 1}) || hours[23] != (Hour{T: hour, Sent: 2, Delivered: 1, Failed: 1}) {
		t.Fatal(hours, events, size, err)
	}
	for i, state := range []string{"dropped", "pending", "delivered", "failed"} {
		r := events[i]
		if r.State != state || r.Seq != int64(4-i) || r.Package == nil || *r.Package != m.To || (r.Latency == nil) != (i < 2) {
			t.Fatal(r)
		}
		name := sender
		if i == 0 {
			name = "后台"
		}
		if r.Token == nil || *r.Token != name {
			t.Fatal(r)
		}
	}
	// An old send acknowledged today belongs only to today's ack statistics.
	if _, err := s.db.Exec("UPDATE history SET ts=? WHERE seq=1", now.Add(-25*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	list, err := s.Tokens(ctx, id, now)
	if err != nil || list[0].Sent != 2 || list[0].Failed != 0 {
		t.Fatal(list, err)
	}
}

func TestSessionValidityAndCleanup(t *testing.T) {
	s := openStore(t, ":memory:")
	ctx := t.Context()
	now := time.Now()
	hash := config.Digest(NewSecret())
	if err := s.StartSession(ctx, AdminSession{Hash: hash, IP: "ip", Agent: "agent", Tag: "tag", Created: now}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		offset time.Duration
		tag    string
		valid  bool
	}{{time.Second, "tag", true}, {time.Minute, "tag", true}, {2 * time.Minute, "changed", false}, {SessionLifetime, "tag", false}} {
		ok, err := s.Session(ctx, hash, tc.tag, now.Add(tc.offset))
		if err != nil || ok != tc.valid {
			t.Fatal(ok, err)
		}
		var seen int64
		if err := s.db.QueryRow("SELECT last_seen_at FROM admin_sessions").Scan(&seen); err != nil || seen != now.Add(min(time.Minute, tc.offset/time.Minute*time.Minute)).UnixMilli() {
			t.Fatal(seen, err)
		}
	}
	if err := s.StartSession(ctx, AdminSession{Hash: "expired", Tag: "changed", Created: now.Add(-SessionLifetime)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Cleanup(ctx, now, "changed"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow("SELECT count(*) FROM admin_sessions").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func TestPasswordAndSessionCommitTogether(t *testing.T) {
	s := openStore(t, ":memory:")
	ctx := t.Context()
	session := AdminSession{Hash: config.Digest(NewSecret()), Tag: "original", Created: time.Now()}
	if err := s.SetAdminPassword(ctx, "original", true, session); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAdminPassword(ctx, "duplicate", true, session); !errors.Is(err, ErrPasswordSet) {
		t.Fatal("setup overwrote an existing password", err)
	}
	_, err := s.db.Exec(`CREATE TRIGGER reject_session BEFORE INSERT ON admin_sessions
		BEGIN SELECT RAISE(ABORT,'session insert failed'); END`)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetAdminPassword(ctx, "replacement", false, session); err == nil {
		t.Fatal("expected session insert failure")
	}
	if hash, err := s.AdminPasswordHash(ctx); err != nil || hash != "original" {
		t.Fatal("failed change did not restore password", err)
	}
	if ok, err := s.Session(ctx, session.Hash, session.Tag, time.Now()); err != nil || !ok {
		t.Fatal("failed change did not restore session", err)
	}
	if _, err := s.ResetAdminPassword(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAdminPassword(ctx, "initial", true, session); err == nil {
		t.Fatal("expected first session insert failure")
	}
	if _, err := s.AdminPasswordHash(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("failed setup left a password", err)
	}
}

func TestEnqueueChecksLiveCredentials(t *testing.T) {
	s := openStore(t, ":memory:")
	ctx := context.Background()
	cfg := config.Config{Devices: []config.Device{{ID: "x", Token: NewSecret()}}}
	if err := s.Import(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RevokeDevice(ctx, "x", 1); err != nil {
		t.Fatal(err)
	}
	for target, want := range map[string]error{"": ErrNoDevices, "x": ErrUnknownDevice} {
		if _, err := s.Enqueue(ctx, target, 0, protocol.Message{}, "", "", 2, 3, 4); !errors.Is(err, want) {
			t.Fatal(err)
		}
	}
}

func TestMigrateVersionTwoSession(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v2.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(schema+credentialsSchema+`ALTER TABLE history ADD COLUMN pkg TEXT;
 ALTER TABLE history ADD COLUMN token_id INTEGER; ALTER TABLE queue ADD COLUMN token_id INTEGER;
 INSERT INTO meta VALUES('epoch','existing'); INSERT INTO admin_sessions VALUES('hash',0,?,0,'ip','agent','tag');
 PRAGMA user_version=2`, time.Now().Add(time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	if s.Epoch != "existing" {
		t.Fatal("lost epoch")
	}
	err = s.AdminTransaction(t.Context(), func(tx *AdminTx) error {
		session, err := tx.Session("hash", "tag", time.Now())
		if err == nil && (session.Method != "password" || session.PasskeyID != nil) {
			t.Fatal("old session method")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestRecoveryConsumptionRollsBackWithSession(t *testing.T) {
	s := openStore(t, ":memory:")
	ctx := t.Context()
	session := AdminSession{Hash: config.Digest(NewSecret()), Created: time.Now()}
	if err := s.StartSession(ctx, session); err != nil {
		t.Fatal(err)
	}
	code := config.Digest(NewSecret())
	err := s.AdminTransaction(ctx, func(tx *AdminTx) error { return tx.ReplaceCodes([]string{code}, time.Now().UnixMilli()) })
	if err != nil {
		t.Fatal(err)
	}
	err = s.AdminTransaction(ctx, func(tx *AdminTx) error {
		if err := tx.ConsumeCode(code); err != nil {
			return err
		}
		return tx.StartSession(session) // Duplicate hash forces the entire login to roll back.
	})
	if err == nil {
		t.Fatal("expected session conflict")
	}
	err = s.AdminTransaction(ctx, func(tx *AdminTx) error { return tx.ConsumeCode(code) })
	if err != nil {
		t.Fatal("failed login spent the recovery code", err)
	}
}

func TestPasskeyIDAfterDelete(t *testing.T) {
	s := openStore(t, ":memory:")
	var oldID, newID int64
	err := s.AdminTransaction(t.Context(), func(tx *AdminTx) error {
		key := Passkey{CredentialID: []byte{1}, PublicKey: []byte{2}}
		if err := tx.AddPasskey(&key); err != nil {
			return err
		}
		oldID = key.ID
		if err := tx.DeletePasskey(oldID); err != nil {
			return err
		}
		key.CredentialID = []byte{3}
		if err := tx.AddPasskey(&key); err != nil {
			return err
		}
		newID = key.ID
		return nil
	})
	if err != nil || newID <= oldID {
		t.Fatal("passkey IDs after replacement", oldID, newID, err)
	}
}

func TestAdminResetsWaitForWriter(t *testing.T) {
	for _, password := range []bool{true, false} {
		name := "reset-admin-2fa"
		if password {
			name = "reset-admin-password"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "xpush.db")
			owner := openStore(t, path)
			// Open both handles first so startup writes cannot mask a deferred transaction upgrade.
			reset := openStore(t, path)
			lock, err := owner.db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Rollback()
			if _, err := lock.Exec("INSERT INTO meta VALUES('admin_totp_secret',?)", NewSecret()); err != nil {
				t.Fatal(err)
			}
			started := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				close(started)
				var enabled bool
				var err error
				if password {
					enabled, err = reset.ResetAdminPassword(t.Context())
				} else {
					enabled, _, err = reset.ResetAdmin2FA(t.Context())
				}
				if err == nil && !enabled {
					err = errors.New("reset did not observe the committed factor")
				}
				done <- err
			}()
			<-started
			select {
			case err := <-done:
				t.Fatalf("reset finished while writer still held lock: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if err := lock.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal("reset after lock release", err)
			}
		})
	}
}

func TestMigrateVersionFourClients(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v4.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := old.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(schema); err != nil {
		t.Fatal(err)
	}
	for _, step := range []func(*sql.Tx) error{migrateCredentials, migrateAdminSecurity, migrateRecall} {
		if err := step(tx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(`INSERT INTO devices VALUES('a',42,12);
        INSERT INTO device_credentials(id,hash,prefix,source,created_at) VALUES('a','hash','prefix','admin',0);
        PRAGMA user_version=4`); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := openStore(t, path)
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil || version != 6 {
		t.Fatal(version, err)
	}
	devices, err := s.Devices(t.Context(), true, "a", time.Now())
	if err != nil || len(devices) != 1 || devices[0].Client != nil || devices[0].LastHeartbeat == nil || *devices[0].LastHeartbeat != 12 {
		t.Fatal(devices, err)
	}
	if err := s.ReportClient(t.Context(), "a", ClientInfo{Version: "0.9.0", SeenAt: 123}); err != nil {
		t.Fatal(err)
	}
	var seq int
	if err := s.db.QueryRow("SELECT seq FROM devices WHERE id='a'").Scan(&seq); err != nil || seq != 42 {
		t.Fatal(seq, err)
	}
}

func TestTokenSecrets(t *testing.T) {
	s := openStore(t, ":memory:")
	ctx := t.Context()
	read := func(id int64) (string, error) {
		var secret string
		err := s.AdminTransaction(ctx, func(tx *AdminTx) error {
			var err error
			secret, err = tx.TokenSecret(id)
			return err
		})
		return secret, err
	}
	viewable := func(id int64) bool {
		list, err := s.Tokens(ctx, id, time.Now())
		if err != nil || len(list) != 1 {
			t.Fatal(list, err)
		}
		return list[0].Viewable
	}
	name, secret := "app", NewSecret()
	id, err := s.CreateToken(ctx, TokenPatch{Name: &name}, secret, 1)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := read(id); err != nil || got != secret || !viewable(id) {
		t.Fatal("new token not viewable", err)
	}
	// A row from before version 6 has only its hash until the config that holds it is imported.
	if _, err := s.db.Exec("UPDATE api_tokens SET secret=NULL WHERE id=?", id); err != nil {
		t.Fatal(err)
	}
	if _, err := read(id); !errors.Is(err, ErrNoSecret) || viewable(id) {
		t.Fatal("hash-only token viewable", err)
	}
	if err := s.Import(ctx, config.Config{API: []config.Credential{{Name: "other", Token: secret}}}, slog.New(slog.NewTextHandler(io.Discard, nil))); err != nil {
		t.Fatal(err)
	}
	if got, err := read(id); err != nil || got != secret {
		t.Fatal("config import did not restore secret", err)
	}
	if err := s.RevokeToken(ctx, id, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := read(id); !errors.Is(err, ErrRevoked) || viewable(id) {
		t.Fatal("revoked token viewable", err)
	}
	var stored *string
	if err := s.db.QueryRow("SELECT secret FROM api_tokens WHERE id=?", id).Scan(&stored); err != nil || stored != nil {
		t.Fatal("revoked secret kept", err)
	}
	if _, err := read(id + 1); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
}
