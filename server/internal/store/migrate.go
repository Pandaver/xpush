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
		if version > 7 {
			return fmt.Errorf("unsupported database version %d", version)
		}
		if version == 7 {
			return nil
		}
		if _, err := tx.Exec(schema); err != nil {
			return err
		}
		// Each step upgrades from the version before it, in the order the features shipped.
		for _, step := range []struct {
			version int
			apply   func(*sql.Tx) error
		}{{2, migrateCredentials}, {3, migrateAdminSecurity}, {4, migrateRecall}, {5, migrateClientInfo}, {6, migrateTokenSecrets}, {7, migrateFCM}} {
			if version < step.version {
				if err := step.apply(tx); err != nil {
					return err
				}
			}
		}
		_, err := tx.Exec("PRAGMA user_version=7")
		return err
	})
}

func addColumns(tx *sql.Tx, cols []struct{ table, name, kind string }) error {
	for _, col := range cols {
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

func migrateCredentials(tx *sql.Tx) error {
	if _, err := tx.Exec(credentialsSchema); err != nil {
		return err
	}
	return addColumns(tx, []struct{ table, name, kind string }{
		{"history", "pkg", "TEXT"}, {"history", "token_id", "INTEGER"}, {"queue", "token_id", "INTEGER"},
	})
}

// Version 3: admin two-step verification and passkeys.
func migrateAdminSecurity(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE admin_recovery_codes(hash TEXT PRIMARY KEY, created_at INTEGER NOT NULL);
CREATE TABLE admin_passkeys(id INTEGER PRIMARY KEY AUTOINCREMENT, credential_id BLOB NOT NULL UNIQUE, rp_id TEXT NOT NULL,
 public_key BLOB NOT NULL, algorithm INTEGER NOT NULL, sign_count INTEGER NOT NULL, backup_eligible INTEGER NOT NULL,
 transports TEXT NOT NULL DEFAULT '[]', name TEXT NOT NULL, created_at INTEGER NOT NULL, last_used_at INTEGER);
ALTER TABLE admin_sessions ADD COLUMN method TEXT NOT NULL DEFAULT 'password';
ALTER TABLE admin_sessions ADD COLUMN passkey_id INTEGER;`)
	return err
}

// Version 4: recall by message id.
func migrateRecall(tx *sql.Tx) error {
	if err := addColumns(tx, []struct{ table, name, kind string }{
		{"history", "message_id", "TEXT"}, {"history", "op", "TEXT"},
		{"history", "collapse_id", "TEXT NOT NULL DEFAULT ''"}, {"history", "user_id", "INTEGER NOT NULL DEFAULT 0"},
		{"history", "collapsed", "INTEGER NOT NULL DEFAULT 0"}, {"history", "replaced", "INTEGER NOT NULL DEFAULT 0"},
		{"history", "recall_result", "TEXT NOT NULL DEFAULT ''"}, {"history", "recalled_at", "INTEGER"},
		{"history", "dispatched", "INTEGER NOT NULL DEFAULT 0"}, {"queue", "dispatched", "INTEGER NOT NULL DEFAULT 0"},
	}); err != nil {
		return err
	}
	_, err := tx.Exec(`
CREATE INDEX history_message ON history(message_id);
CREATE INDEX history_collapse ON history(device,pkg,collapse_id,seq) WHERE op='post' AND collapse_id<>'';
CREATE TRIGGER queue_dispatched AFTER UPDATE OF dispatched ON queue WHEN OLD.dispatched=0 AND NEW.dispatched=1
BEGIN UPDATE history SET dispatched=1 WHERE device=NEW.device AND seq=NEW.seq; END;
CREATE TRIGGER retain_replacement BEFORE DELETE ON history
WHEN OLD.op='post' AND OLD.collapse_id<>'' AND (OLD.dispatched OR OLD.acked IS NOT NULL) AND coalesce(OLD.result,'')=''
BEGIN
 UPDATE history SET replaced=1 WHERE device=OLD.device AND pkg=OLD.pkg
 AND collapse_id=OLD.collapse_id AND collapse_id<>'' AND op='post' AND seq<OLD.seq AND replaced=0 AND recall_result='';
END;`)
	return err
}

// Version 5: the last client report accepted from an active device.
func migrateClientInfo(tx *sql.Tx) error {
	if err := addColumns(tx, []struct{ table, name, kind string }{
		{"devices", "client_version", "TEXT"}, {"devices", "client_brand", "TEXT"},
		{"devices", "client_model", "TEXT"}, {"devices", "client_android", "TEXT"},
		{"devices", "client_sdk", "INTEGER"}, {"devices", "client_root", "TEXT"},
		{"devices", "client_seen_at", "INTEGER"},
	}); err != nil {
		return err
	}
	_, err := tx.Exec("CREATE INDEX history_package_time ON history(pkg,ts DESC,seq DESC)")
	return err
}

// Version 6: API tokens keep their full value so the admin can view them again.
// Older rows stay hash-only until the config that created them is imported again.
func migrateTokenSecrets(tx *sql.Tx) error {
	return addColumns(tx, []struct{ table, name, kind string }{{"api_tokens", "secret", "TEXT"}})
}

// Version 7: FCM takeover. Per-device MCS credentials (encrypted), the relay
// allow/block list, received-message dedup, and hourly delivery stats. The
// queue gains an `op` column so FCM rows keep a separate quota from push/cancel.
func migrateFCM(tx *sql.Tx) error {
	if err := addColumns(tx, []struct{ table, name, kind string }{
		{"queue", "op", "TEXT NOT NULL DEFAULT 'post'"},
	}); err != nil {
		return err
	}
	_, err := tx.Exec(`
CREATE TABLE fcm_devices(device TEXT PRIMARY KEY, enabled INTEGER NOT NULL DEFAULT 0,
 android_id TEXT NOT NULL DEFAULT '', token_cipher BLOB, token_nonce BLOB,
 key_fp TEXT NOT NULL DEFAULT '', generation INTEGER NOT NULL DEFAULT 0,
 last_checkin INTEGER, created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL);
CREATE TABLE fcm_allow(device TEXT NOT NULL, pkg TEXT NOT NULL, allowed INTEGER NOT NULL DEFAULT 1,
 all_priorities INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(device,pkg));
CREATE TABLE fcm_stats(device TEXT NOT NULL, pkg TEXT NOT NULL, bucket INTEGER NOT NULL,
 recv INTEGER NOT NULL DEFAULT 0, delivered INTEGER NOT NULL DEFAULT 0,
 failed INTEGER NOT NULL DEFAULT 0, filtered INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(device,pkg,bucket));
CREATE INDEX fcm_stats_bucket ON fcm_stats(bucket);
CREATE TABLE fcm_persistent_ids(device TEXT NOT NULL, persistent_id TEXT NOT NULL,
 received_at INTEGER NOT NULL, PRIMARY KEY(device,persistent_id));
CREATE INDEX fcm_pid_time ON fcm_persistent_ids(device,received_at);`)
	return err
}
