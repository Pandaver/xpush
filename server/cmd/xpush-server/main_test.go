package main

import (
	"bytes"
	"database/sql"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"xpush/server/internal/config"
	"xpush/server/internal/server"
	"xpush/server/internal/store"
)

func TestResetAdminPassword(t *testing.T) {
	hash, err := config.GeneratePasswordHash(store.NewSecret())
	if err != nil {
		t.Fatal(err)
	}
	for _, configured := range []bool{false, true} {
		dir := t.TempDir()
		path := filepath.Join(dir, "custom.toml")
		dbPath := filepath.Join(dir, "xpush.db")
		var toml string
		if configured {
			toml = "admin_password_hash = '" + hash + "'"
		}
		if configured {
			if err := os.WriteFile(path, []byte(toml), 0600); err != nil {
				t.Fatal(err)
			}
		}
		db, err := store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		epoch := db.Epoch
		session := store.AdminSession{Hash: config.Digest(store.NewSecret()), Tag: config.Digest(hash)[:16], Created: time.Now()}
		if err := db.SetAdminPassword(t.Context(), hash, true, session); err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		if err := resetAdminPassword(path, &output); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(output.String(), "已清除后台密码。重启服务后 30 分钟内打开 /admin/ 重新设置。") || strings.Contains(output.String(), "配置文件中的 admin_password_hash 仍然生效，需要先删除它") != configured {
			t.Fatal("incorrect reset notice")
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		db, err = store.Open(dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		if _, err := db.AdminPasswordHash(t.Context()); !errors.Is(err, sql.ErrNoRows) || db.Epoch != epoch {
			t.Fatal("expected just the password meta entry to be removed", err)
		}
		if ok, err := db.Session(t.Context(), session.Hash, session.Tag, time.Now()); ok || err != nil {
			t.Fatal("session after reset", ok, err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatal(err)
		}
		app, err := server.New(db, cfg, certLogger())
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		app.ServeHTTP(w, httptest.NewRequest("GET", "/admin/api/session", nil))
		if configured && w.Code != 401 || !configured && (w.Code != 503 || !strings.Contains(w.Body.String(), "setup_required")) {
			t.Fatal("unexpected state after restart", w.Code, w.Body)
		}
	}
}

func TestResetAdmin2FAOnRunningServer(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	db, err := store.Open(filepath.Join(dir, "xpush.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	password := store.NewSecret()
	hash, err := config.GeneratePasswordHash(password)
	if err != nil {
		t.Fatal(err)
	}
	tag := config.Digest(hash)[:16]
	cookie := store.NewSecret()
	session := store.AdminSession{Hash: config.Digest(cookie), Tag: tag, Created: time.Now()}
	if err = db.SetAdminPassword(t.Context(), hash, true, session); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	app, err := server.New(db, cfg, certLogger())
	if err != nil {
		t.Fatal(err)
	}
	err = db.AdminTransaction(t.Context(), func(tx *store.AdminTx) error {
		if err := tx.EnableTOTP("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567", 1, []string{config.Digest(store.NewSecret())}, session.Hash, time.Now().UnixMilli()); err != nil {
			return err
		}
		return tx.AddPasskey(&store.Passkey{CredentialID: []byte{1}, PublicKey: []byte{2}})
	})
	if err != nil {
		t.Fatal(err)
	}
	call := func(method, endpoint, body string) int {
		r := httptest.NewRequest(method, "https://push.example/admin/api/"+endpoint, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-XPush-Admin", "1")
		r.Header.Set("Cookie", "xpush_admin="+cookie)
		w := httptest.NewRecorder()
		app.ServeHTTP(w, r)
		return w.Code
	}
	login := `{"password":"` + password + `"}`
	if call("POST", "login", login) != 401 || call("GET", "session", "") != 200 {
		t.Fatal("initial auth state")
	}
	var out bytes.Buffer
	if err := resetAdmin2FA(path, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "删除 1 个通行密钥") || call("GET", "session", "") != 401 || call("POST", "login", login) != 204 {
		t.Fatal("live reset failed")
	}
	out.Reset()
	if err := resetAdmin2FA(path, &out); err != nil || !strings.Contains(out.String(), "两步验证原本未开启") {
		t.Fatal("repeat reset", err)
	}
}

func TestResetCommandsWithActiveWriter(t *testing.T) {
	for _, tc := range []struct {
		name   string
		run    func(string, io.Writer) error
		notice string
	}{
		{"reset-admin-password", resetAdminPassword, "两步验证和通行密钥保持不变"},
		{"reset-admin-2fa", resetAdmin2FA, "已关闭后台两步验证"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "xpush.db")
			db, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			writer, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer writer.Close()
			tx, err := writer.Begin()
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.Exec("INSERT INTO meta VALUES('admin_totp_secret',?)", store.NewSecret()); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			done := make(chan error, 1)
			go func() { done <- tc.run(filepath.Join(dir, "config.toml"), &out) }()
			select {
			case err := <-done:
				t.Fatalf("command returned before commit: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), tc.notice) {
				t.Fatal("incorrect factor state in command output")
			}
		})
	}
}
