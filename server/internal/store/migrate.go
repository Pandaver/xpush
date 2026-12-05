package store

import (
	"context"
	"database/sql"
	"fmt"
)

const credentialsSchema = `
CREATE TABLE IF NOT EXISTS api_tokens(id INTEGER PRIMARY KEY, name TEXT NOT NULL, hash TEXT NOT NULL UNIQUE, prefix TEXT NOT NULL,
 source TEXT NOT NULL, packages TEXT NOT NULL DEFAULT '[]', expires_at INTEGER, created_at INTEGER NOT NULL,
 last_used_at INTEGER, uses INTEGER NOT NULL DEFAULT 0, revoked_at INTEGER);
CREATE UNIQUE INDEX IF NOT EXISTS api_token_names ON api_tokens(name) WHERE revoked_at IS NULL;
CREATE TABLE IF NOT EXISTS device_credentials(id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', hash TEXT NOT NULL UNIQUE,
 prefix TEXT NOT NULL, source TEXT NOT NULL, created_at INTEGER NOT NULL, revoked_at INTEGER);
CREATE TABLE IF NOT EXISTS admin_sessions(hash TEXT PRIMARY KEY, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL,
 last_seen_at INTEGER NOT NULL, ip TEXT NOT NULL, user_agent TEXT NOT NULL, pw_tag TEXT NOT NULL);
`

func (s *Store) migrate() error {
	return s.transaction(context.Background(), func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version > 3 {
			return fmt.Errorf("unsupported database version %d", version)
		}
		if version == 3 {
			return nil
		}
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		if version < 2 {
			if err := migrateCredentials(tx); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`CREATE TABLE admin_recovery_codes(hash TEXT PRIMARY KEY, created_at INTEGER NOT NULL);
CREATE TABLE admin_passkeys(id INTEGER PRIMARY KEY AUTOINCREMENT, credential_id BLOB NOT NULL UNIQUE, rp_id TEXT NOT NULL,
 public_key BLOB NOT NULL, algorithm INTEGER NOT NULL, sign_count INTEGER NOT NULL, backup_eligible INTEGER NOT NULL,
 transports TEXT NOT NULL DEFAULT '[]', name TEXT NOT NULL, created_at INTEGER NOT NULL, last_used_at INTEGER);
ALTER TABLE admin_sessions ADD COLUMN method TEXT NOT NULL DEFAULT 'password';
ALTER TABLE admin_sessions ADD COLUMN passkey_id INTEGER;
PRAGMA user_version=3;`)
		return err
	})
}

func migrateCredentials(tx *sql.Tx) error {
	if _, err := tx.Exec(credentialsSchema); err != nil {
		return err
	}
	for _, col := range []struct{ table, name, kind string }{{"history", "pkg", "TEXT"}, {"history", "token_id", "INTEGER"}, {"queue", "token_id", "INTEGER"}} {
		var exists bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM pragma_table_info(?) WHERE name=?)", col.table, col.name).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if _, err := tx.Exec("ALTER TABLE " + col.table + " ADD COLUMN " + col.name + " " + col.kind); err != nil {
				return err
			}
		}
	}
	return nil
}
