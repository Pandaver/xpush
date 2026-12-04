package main

import (
	"bytes"
	"database/sql"
	"errors"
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
