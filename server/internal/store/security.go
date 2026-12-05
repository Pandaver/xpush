package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// AdminTx keeps credential consumption, revocation and session creation atomic,
// including against recovery commands running in a separate process.
type AdminTx struct {
	ctx context.Context
	tx  *sql.Tx
}

func (s *Store) AdminTransaction(ctx context.Context, fn func(*AdminTx) error) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return fn(&AdminTx{ctx, tx}) })
}

type SessionInfo struct {
	Method    string `json:"method"`
	PasskeyID *int64 `json:"passkey_id"`
}

func (a *AdminTx) Session(hash, tag string, now time.Time) (SessionInfo, error) {
	var info SessionInfo
	err := a.tx.QueryRowContext(a.ctx, "SELECT method,passkey_id FROM admin_sessions WHERE hash=? AND pw_tag=? AND expires_at>?", hash, tag, now.UnixMilli()).Scan(&info.Method, &info.PasskeyID)
	return info, err
}

func (a *AdminTx) StartSession(session AdminSession) error { return session.insert(a.ctx, a.tx) }

type TOTPState struct {
	Secret   *string
	LastStep *int64
	Codes    int
}

func (a *AdminTx) TOTP() (TOTPState, error) {
	var state TOTPState
	err := a.tx.QueryRowContext(a.ctx, `SELECT (SELECT value FROM meta WHERE key='admin_totp_secret'),
 (SELECT value FROM meta WHERE key='admin_totp_last_step'), (SELECT count(*) FROM admin_recovery_codes)`).Scan(&state.Secret, &state.LastStep, &state.Codes)
	return state, err
}

func (a *AdminTx) SetStep(step int64) error {
	_, err := a.tx.ExecContext(a.ctx, "INSERT OR REPLACE INTO meta VALUES('admin_totp_last_step',?)", step)
	return err
}

func (a *AdminTx) ConsumeCode(hash string) error {
	return requireRow(a.tx.ExecContext(a.ctx, "DELETE FROM admin_recovery_codes WHERE hash=?", hash))
}

func (a *AdminTx) ReplaceCodes(hashes []string, now int64) error {
	if _, err := a.tx.ExecContext(a.ctx, "DELETE FROM admin_recovery_codes"); err != nil {
		return err
	}
	for _, hash := range hashes {
		if _, err := a.tx.ExecContext(a.ctx, "INSERT INTO admin_recovery_codes VALUES(?,?)", hash, now); err != nil {
			return err
		}
	}
	return nil
}

func (a *AdminTx) EnableTOTP(secret string, step int64, hashes []string, keep string, now int64) error {
	if _, err := a.tx.ExecContext(a.ctx, "INSERT INTO meta VALUES('admin_totp_secret',?)", secret); err != nil {
		return err
	}
	if err := a.SetStep(step); err != nil {
		return err
	}
	if err := a.ReplaceCodes(hashes, now); err != nil {
		return err
	}
	_, err := a.tx.ExecContext(a.ctx, "DELETE FROM admin_sessions WHERE hash<>?", keep)
	return err
}

func (a *AdminTx) DisableTOTP() error {
	_, err := a.tx.ExecContext(a.ctx, `DELETE FROM meta WHERE key IN ('admin_totp_secret','admin_totp_last_step');
 DELETE FROM admin_recovery_codes`)
	return err
}

func (a *AdminTx) UserHandle() (string, error) {
	var id string
	err := a.tx.QueryRowContext(a.ctx, "SELECT value FROM meta WHERE key='admin_webauthn_user'").Scan(&id)
	return id, err
}

func (a *AdminTx) EnsureUserHandle(candidate string) (string, error) {
	if _, err := a.tx.ExecContext(a.ctx, "INSERT INTO meta VALUES('admin_webauthn_user',?) ON CONFLICT(key) DO NOTHING", candidate); err != nil {
		return "", err
	}
	return a.UserHandle()
}

type Passkey struct {
	ID             int64    `json:"id"`
	Name           string   `json:"name"`
	RPID           string   `json:"rp_id"`
	Created        int64    `json:"created_at"`
	LastUsed       *int64   `json:"last_used_at"`
	BackupEligible bool     `json:"backup_eligible"`
	CredentialID   []byte   `json:"-"`
	PublicKey      []byte   `json:"-"`
	Algorithm      int      `json:"-"`
	SignCount      uint32   `json:"-"`
	Transports     []string `json:"-"`
}

const passkeyColumns = "id,name,rp_id,created_at,last_used_at,backup_eligible,credential_id,public_key,algorithm,sign_count,transports"

func scanPasskey(row interface{ Scan(...any) error }) (Passkey, error) {
	var k Passkey
	var transports string
	err := row.Scan(&k.ID, &k.Name, &k.RPID, &k.Created, &k.LastUsed, &k.BackupEligible, &k.CredentialID, &k.PublicKey, &k.Algorithm, &k.SignCount, &transports)
	if err == nil {
		err = json.Unmarshal([]byte(transports), &k.Transports)
	}
	return k, err
}

func (a *AdminTx) Passkeys() ([]Passkey, error) {
	rows, err := a.tx.QueryContext(a.ctx, "SELECT "+passkeyColumns+" FROM admin_passkeys ORDER BY created_at,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Passkey{}
	for rows.Next() {
		k, err := scanPasskey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

func (a *AdminTx) Credential(id []byte, rp string) (Passkey, error) {
	return scanPasskey(a.tx.QueryRowContext(a.ctx, "SELECT "+passkeyColumns+" FROM admin_passkeys WHERE credential_id=? AND rp_id=?", id, rp))
}

func (a *AdminTx) AddPasskey(k *Passkey) error {
	transports, err := json.Marshal(k.Transports)
	if err != nil {
		return err
	}
	return a.tx.QueryRowContext(a.ctx, `INSERT INTO admin_passkeys(name,rp_id,created_at,backup_eligible,credential_id,public_key,algorithm,sign_count,transports)
 VALUES(?,?,?,?,?,?,?,?,?) RETURNING id`, k.Name, k.RPID, k.Created, k.BackupEligible, k.CredentialID, k.PublicKey, k.Algorithm, k.SignCount, string(transports)).Scan(&k.ID)
}

func (a *AdminTx) UsePasskey(id int64, count uint32, now int64) error {
	return requireRow(a.tx.ExecContext(a.ctx, "UPDATE admin_passkeys SET sign_count=?,last_used_at=? WHERE id=?", count, now, id))
}

func (a *AdminTx) RenamePasskey(id int64, name string) (Passkey, error) {
	return scanPasskey(a.tx.QueryRowContext(a.ctx, "UPDATE admin_passkeys SET name=? WHERE id=? RETURNING "+passkeyColumns, name, id))
}

func (a *AdminTx) DeletePasskey(id int64) error {
	if err := requireRow(a.tx.ExecContext(a.ctx, "DELETE FROM admin_passkeys WHERE id=?", id)); err != nil {
		return err
	}
	_, err := a.tx.ExecContext(a.ctx, "DELETE FROM admin_sessions WHERE passkey_id=?", id)
	return err
}

func (a *AdminTx) FactorStatus() (enabled bool, keys int, err error) {
	err = a.tx.QueryRowContext(a.ctx, "SELECT EXISTS(SELECT 1 FROM meta WHERE key='admin_totp_secret'), (SELECT count(*) FROM admin_passkeys)").Scan(&enabled, &keys)
	return
}

func (s *Store) ResetAdmin2FA(ctx context.Context) (enabled bool, keys int, err error) {
	err = s.AdminTransaction(ctx, func(a *AdminTx) error {
		// Revoke sessions first to acquire the writer lock before reading factor state.
		if _, err := a.tx.ExecContext(ctx, "DELETE FROM admin_sessions"); err != nil {
			return err
		}
		var err error
		enabled, keys, err = a.FactorStatus()
		if err != nil {
			return err
		}
		if err = a.DisableTOTP(); err != nil {
			return err
		}
		_, err = a.tx.ExecContext(ctx, "DELETE FROM admin_passkeys")
		return err
	})
	return
}
