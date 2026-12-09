package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"xpush/server/internal/config"
)

var (
	ErrNameTaken = errors.New("name taken")
	ErrIDTaken   = errors.New("id taken")
	ErrRevoked   = errors.New("token revoked")
	// ErrNoSecret marks a token stored only as a hash, from before version 6.
	ErrNoSecret = errors.New("token secret not stored")
)

func NewSecret() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Store) Import(ctx context.Context, c config.Config, log *slog.Logger) error {
	now := time.Now().UnixMilli()
	return s.transaction(ctx, func(tx *sql.Tx) error {
		for _, a := range c.API {
			hash := config.Digest(a.Token)
			var exists bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM api_tokens WHERE hash=?)", hash).Scan(&exists); err != nil {
				return err
			}
			if exists {
				// Rows imported before version 6 learn their secret from a config that still has it.
				if _, err := tx.ExecContext(ctx, "UPDATE api_tokens SET secret=? WHERE hash=? AND secret IS NULL AND revoked_at IS NULL", a.Token, hash); err != nil {
					return err
				}
				continue
			}
			base := []rune(strings.TrimSpace(a.Name))
			base = base[:min(len(base), 40)]
			name := string(base)
			for n := 2; ; n++ {
				res, err := tx.ExecContext(ctx, `INSERT INTO api_tokens(name,hash,prefix,secret,source,created_at) VALUES(?,?,?,?,'config',?)
 ON CONFLICT(name) WHERE revoked_at IS NULL DO NOTHING`, name, hash, a.Token[:6], a.Token, now)
				if err != nil {
					return err
				}
				count, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if count == 1 {
					break
				}
				suffix := "-" + strconv.Itoa(n)
				name = string(base[:min(len(base), 40-len(suffix))]) + suffix
			}
			log.Info("config_token_imported", "name", name)
		}
		for _, d := range c.Devices {
			hash := config.Digest(d.Token)
			var old string
			err := tx.QueryRowContext(ctx, "SELECT hash FROM device_credentials WHERE id=?", d.ID).Scan(&old)
			switch {
			case err == nil:
				if old != hash {
					log.Info("config_device_ignored", "id", d.ID)
				}
			case errors.Is(err, sql.ErrNoRows):
				res, err := tx.ExecContext(ctx, `INSERT INTO device_credentials(id,hash,prefix,source,created_at) VALUES(?,?,?,'config',?) ON CONFLICT(hash) DO NOTHING`, d.ID, hash, d.Token[:6], now)
				if err != nil {
					return err
				}
				count, err := res.RowsAffected()
				if err != nil {
					return err
				}
				if count == 1 {
					log.Info("config_device_imported", "id", d.ID)
				}
			default:
				return err
			}
		}
		return nil
	})
}

type Token struct {
	ID         int64    `json:"id"`
	Name       string   `json:"name"`
	Prefix     string   `json:"prefix"`
	Source     string   `json:"source"`
	Packages   []string `json:"packages"`
	ExpiresAt  *int64   `json:"expires_at"`
	CreatedAt  int64    `json:"created_at"`
	LastUsedAt *int64   `json:"last_used_at"`
	Uses       int64    `json:"uses"`
	RevokedAt  *int64   `json:"revoked_at"`
	Sent       int64    `json:"sent_24h"`
	Failed     int64    `json:"failed_24h"`
	Viewable   bool     `json:"viewable"`
}

type TokenAuth struct {
	ID        int64
	Packages  []string
	ExpiresAt *int64
}

type Credentials struct {
	API     map[string]TokenAuth
	Devices map[string]string
}

func (s *Store) Credentials(ctx context.Context, now int64) (Credentials, error) {
	c := Credentials{map[string]TokenAuth{}, map[string]string{}}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, "SELECT hash,id,packages,expires_at FROM api_tokens WHERE revoked_at IS NULL AND (expires_at IS NULL OR expires_at>?)", now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var hash, packages string
			var a TokenAuth
			if err := rows.Scan(&hash, &a.ID, &packages, &a.ExpiresAt); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(packages), &a.Packages); err != nil {
				return err
			}
			c.API[hash] = a
		}
		if err := rows.Err(); err != nil {
			return err
		}
		devices, err := tx.QueryContext(ctx, "SELECT hash,id FROM device_credentials WHERE revoked_at IS NULL")
		if err != nil {
			return err
		}
		defer devices.Close()
		for devices.Next() {
			var hash, id string
			if err := devices.Scan(&hash, &id); err != nil {
				return err
			}
			c.Devices[hash] = id
		}
		return devices.Err()
	})
	return c, err
}

func (s *Store) UseToken(ctx context.Context, id, now int64) error {
	_, err := s.db.ExecContext(ctx, "UPDATE api_tokens SET last_used_at=max(coalesce(last_used_at,0),?),uses=uses+1 WHERE id=?", now, id)
	return err
}

func (s *Store) Tokens(ctx context.Context, id int64, now time.Time) ([]Token, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id,t.name,t.prefix,t.source,t.packages,t.expires_at,t.created_at,t.last_used_at,t.uses,t.revoked_at,
 count(h.seq) FILTER (WHERE h.recall_result<>'removed'),count(CASE WHEN h.acked IS NOT NULL AND h.result<>'' THEN 1 END),
 t.secret IS NOT NULL AND t.revoked_at IS NULL
 FROM api_tokens t LEFT JOIN history h ON h.token_id=t.id AND h.ts>=?
 WHERE (?=0 OR t.id=?) GROUP BY t.id ORDER BY t.revoked_at IS NOT NULL,t.created_at DESC,t.id DESC`, now.Add(-24*time.Hour).UnixMilli(), id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Token{}
	for rows.Next() {
		var t Token
		var packages string
		if err := rows.Scan(&t.ID, &t.Name, &t.Prefix, &t.Source, &packages, &t.ExpiresAt, &t.CreatedAt, &t.LastUsedAt, &t.Uses, &t.RevokedAt, &t.Sent, &t.Failed, &t.Viewable); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(packages), &t.Packages); err != nil {
			return nil, err
		}
		list = append(list, t)
	}
	return list, rows.Err()
}

// TokenPatch distinguishes an omitted expiry from an explicit JSON null.
type TokenPatch struct {
	Name      *string
	Packages  []string
	SetExpiry bool
	ExpiresAt *int64
}

func (s *Store) CreateToken(ctx context.Context, p TokenPatch, secret string, now int64) (int64, error) {
	if p.Packages == nil {
		p.Packages = []string{}
	}
	packages, _ := json.Marshal(p.Packages)
	var id int64
	err := s.db.QueryRowContext(ctx, `INSERT INTO api_tokens(name,hash,prefix,secret,source,packages,expires_at,created_at)
 VALUES(?,?,?,?,'admin',?,?,?) ON CONFLICT(name) WHERE revoked_at IS NULL DO NOTHING RETURNING id`, *p.Name, config.Digest(secret), secret[:6], secret, string(packages), p.ExpiresAt, now).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNameTaken
	}
	return id, err
}

func (s *Store) UpdateToken(ctx context.Context, id int64, p TokenPatch) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var revoked bool
		if err := tx.QueryRowContext(ctx, "SELECT revoked_at IS NOT NULL FROM api_tokens WHERE id=?", id).Scan(&revoked); err != nil {
			return err
		}
		if revoked {
			return ErrRevoked
		}
		if p.Name != nil {
			var taken bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM api_tokens WHERE name=? AND revoked_at IS NULL AND id<>?)", *p.Name, id).Scan(&taken); err != nil {
				return err
			}
			if taken {
				return ErrNameTaken
			}
		}
		var packages *string
		if p.Packages != nil {
			b, _ := json.Marshal(p.Packages)
			value := string(b)
			packages = &value
		}
		_, err := tx.ExecContext(ctx, `UPDATE api_tokens SET name=coalesce(?,name),packages=coalesce(?,packages),
 expires_at=CASE WHEN ? THEN ? ELSE expires_at END WHERE id=?`, p.Name, packages, p.SetExpiry, p.ExpiresAt, id)
		return err
	})
}

func requireRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n == 0 {
		return sql.ErrNoRows
	}
	return err
}

func (s *Store) RevokeToken(ctx context.Context, id, now int64) error {
	return requireRow(s.db.ExecContext(ctx, "UPDATE api_tokens SET revoked_at=coalesce(revoked_at,?),secret=NULL WHERE id=?", now, id))
}

// TokenSecret returns an active token's full value. It runs inside the admin
// transaction so the caller's identity check and the read commit together.
func (a *AdminTx) TokenSecret(id int64) (string, error) {
	var secret *string
	var revoked bool
	if err := a.tx.QueryRowContext(a.ctx, "SELECT secret,revoked_at IS NOT NULL FROM api_tokens WHERE id=?", id).Scan(&secret, &revoked); err != nil {
		return "", err
	}
	if revoked {
		return "", ErrRevoked
	}
	if secret == nil {
		return "", ErrNoSecret
	}
	return *secret, nil
}

type Device struct {
	DeviceStatus
	Prefix    string `json:"prefix"`
	Source    string `json:"source"`
	CreatedAt int64  `json:"created_at"`
	RevokedAt *int64 `json:"revoked_at"`
	// FCMCapable is whether the connected module supports FCM takeover; nil
	// while the device is offline.
	FCMCapable *bool `json:"fcm_capable"`
}

func (s *Store) Devices(ctx context.Context, onlyActive bool, id string, now time.Time) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT c.id,c.name,c.prefix,c.source,c.created_at,c.revoked_at,d.last_heartbeat,
 (SELECT count(*) FROM queue WHERE device=c.id AND expires>?),
 (SELECT count(*) FROM queue WHERE device=c.id AND expires>? AND op='fcm'),
 (SELECT count(*) FROM heartbeats WHERE device=c.id AND ts>=?),
 (SELECT avg(interval_ms) FROM heartbeats WHERE device=c.id AND ts>=?),
 coalesce(d.client_version,''),coalesce(d.client_brand,''),coalesce(d.client_model,''),coalesce(d.client_android,''),
 d.client_sdk,coalesce(d.client_root,''),d.client_seen_at
 FROM device_credentials c LEFT JOIN devices d ON d.id=c.id
 WHERE (NOT ? OR c.revoked_at IS NULL) AND (?='' OR c.id=?) ORDER BY c.id`,
		now.UnixMilli(), now.UnixMilli(), now.Add(-24*time.Hour).UnixMilli(), now.Add(-24*time.Hour).UnixMilli(), onlyActive, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Device{}
	for rows.Next() {
		var d Device
		var c ClientInfo
		var seen *int64
		if err := rows.Scan(&d.ID, &d.Name, &d.Prefix, &d.Source, &d.CreatedAt, &d.RevokedAt, &d.LastHeartbeat, &d.Pending, &d.PendingFCM, &d.Heartbeats, &d.AvgInterval,
			&c.Version, &c.Brand, &c.Model, &c.Android, &c.SDK, &c.Root, &seen); err != nil {
			return nil, err
		}
		if seen != nil {
			c.SeenAt = *seen
			d.Client = &c
		}
		list = append(list, d)
	}
	return list, rows.Err()
}

func (s *Store) CreateDevice(ctx context.Context, id, name, secret string, now int64) error {
	err := requireRow(s.db.ExecContext(ctx, `INSERT INTO device_credentials(id,name,hash,prefix,source,created_at) VALUES(?,?,?,?,'admin',?) ON CONFLICT(id) DO NOTHING`, id, name, config.Digest(secret), secret[:6], now))
	if errors.Is(err, sql.ErrNoRows) {
		return ErrIDTaken
	}
	return err
}

func (s *Store) RenameDevice(ctx context.Context, id, name string) error {
	return requireRow(s.db.ExecContext(ctx, "UPDATE device_credentials SET name=? WHERE id=?", name, id))
}

func (s *Store) ResetDevice(ctx context.Context, id, secret string) error {
	return requireRow(s.db.ExecContext(ctx, "UPDATE device_credentials SET hash=?,prefix=?,revoked_at=NULL WHERE id=?", config.Digest(secret), secret[:6], id))
}

func (s *Store) RevokeDevice(ctx context.Context, id string, now int64) ([]Drop, error) {
	var dropped []Drop
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := requireRow(tx.ExecContext(ctx, "UPDATE device_credentials SET revoked_at=coalesce(revoked_at,?) WHERE id=?", now, id)); err != nil {
			return err
		}
		var err error
		dropped, err = drop(ctx, tx, "revoked", "DELETE FROM queue WHERE device=?", id)
		if err != nil {
			return err
		}
		// Tear down any FCM takeover state so the server stops consuming this
		// device's Google push once its XPush credential is revoked.
		for _, q := range []string{
			"DELETE FROM fcm_devices WHERE device=?",
			"DELETE FROM fcm_persistent_ids WHERE device=?",
			"DELETE FROM fcm_allow WHERE device=?",
			"DELETE FROM fcm_stats WHERE device=?",
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return err
			}
		}
		return nil
	})
	return dropped, err
}
