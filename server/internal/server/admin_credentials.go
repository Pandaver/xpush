package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"xpush/server/internal/store"
)

var deviceID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,31}$`)

func readName(raw json.RawMessage, allowEmpty bool) (*string, bool) {
	var value *string
	if json.Unmarshal(raw, &value) != nil || value == nil {
		return nil, false
	}
	name := strings.TrimSpace(*value)
	return &name, (allowEmpty || name != "") && utf8.RuneCountInString(name) <= 40 && strings.IndexFunc(name, unicode.IsControl) < 0
}

func tokenPatch(w http.ResponseWriter, r *http.Request, create bool) (store.TokenPatch, bool) {
	var fields struct {
		Name, Packages json.RawMessage
		Expires        json.RawMessage `json:"expires_at"`
	}
	var p store.TokenPatch
	if !adminJSON(w, r, &fields) {
		return p, false
	}
	if fields.Name != nil || create {
		name, ok := readName(fields.Name, false)
		if !ok {
			fail(w, 400, "invalid_name")
			return p, false
		}
		p.Name = name
	}
	if fields.Packages != nil {
		var list []string
		if json.Unmarshal(fields.Packages, &list) != nil || list == nil {
			fail(w, 400, "invalid_packages")
			return p, false
		}
		seen := map[string]bool{}
		p.Packages = []string{}
		for _, pkg := range list {
			if !packageName.MatchString(pkg) {
				fail(w, 400, "invalid_packages")
				return p, false
			}
			if !seen[pkg] {
				p.Packages = append(p.Packages, pkg)
				seen[pkg] = true
			}
		}
		if len(p.Packages) > 50 {
			fail(w, 400, "invalid_packages")
			return p, false
		}
	}
	if fields.Expires != nil {
		p.SetExpiry = true
		if !bytes.Equal(fields.Expires, []byte("null")) {
			var expires int64
			if json.Unmarshal(fields.Expires, &expires) != nil || expires <= time.Now().UnixMilli() {
				fail(w, 400, "invalid_expires_at")
				return p, false
			}
			p.ExpiresAt = &expires
		}
	}
	if p.Name == nil && p.Packages == nil && !p.SetExpiry {
		fail(w, 400, "invalid_input")
		return p, false
	}
	return p, true
}

type mutation struct {
	Item   any    `json:"item"`
	Secret string `json:"token,omitempty"`
}

func (s *Server) adminTokens(w http.ResponseWriter, r *http.Request, rt adminRoute) {
	if r.Method == "GET" {
		list, err := s.db.Tokens(r.Context(), 0, time.Now())
		if err != nil {
			s.dbError(w, err)
			return
		}
		reply(w, 200, map[string]any{"tokens": list})
		return
	}
	var patch store.TokenPatch
	if rt.endpoint == "tokens" {
		var ok bool
		patch, ok = tokenPatch(w, r, rt.tokenID == 0)
		if !ok {
			return
		}
	}
	out, err := s.changeToken(r.Context(), rt, patch)
	if err != nil {
		s.adminError(w, err)
		return
	}
	status := 200
	if rt.tokenID == 0 {
		status = 201
	}
	reply(w, status, out)
}

func (s *Server) changeToken(ctx context.Context, rt adminRoute, p store.TokenPatch) (mutation, error) {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	id := rt.tokenID
	out := mutation{}
	now := time.Now()
	var err error
	switch {
	case rt.endpoint == "tokens/revoke":
		err = s.db.RevokeToken(ctx, id, now.UnixMilli())
		if err == nil {
			s.log.Info("admin_token_revoked", "id", id)
		}
	case id == 0:
		out.Secret = store.NewSecret()
		id, err = s.db.CreateToken(ctx, p, out.Secret, now.UnixMilli())
		if err == nil {
			s.log.Info("admin_token_created", "id", id, "name", *p.Name)
		}
	default:
		err = s.db.UpdateToken(ctx, id, p)
		if err == nil {
			s.log.Info("admin_token_updated", "id", id)
		}
	}
	if err != nil {
		return mutation{}, err
	}
	if err := s.reload(); err != nil {
		return mutation{}, err
	}
	list, err := s.db.Tokens(ctx, id, now)
	if err != nil {
		return mutation{}, err
	}
	out.Item = list[0]
	return out, nil
}

func (s *Server) adminDevices(w http.ResponseWriter, r *http.Request, rt adminRoute) {
	if r.Method == "GET" {
		list, err := s.deviceList(r.Context(), false, "", time.Now())
		if err != nil {
			s.dbError(w, err)
			return
		}
		reply(w, 200, map[string]any{"devices": list})
		return
	}
	name := ""
	creating := rt.key == ""
	if (creating || rt.endpoint == "devices/reset") && !validModuleHost(r.Host) {
		fail(w, 400, "invalid_host")
		return
	}
	if rt.endpoint == "devices" {
		var raw json.RawMessage
		if creating {
			var body struct {
				ID   json.RawMessage `json:"id"`
				Name json.RawMessage `json:"name"`
			}
			if !adminJSON(w, r, &body) {
				return
			}
			if json.Unmarshal(body.ID, &rt.key) != nil || !deviceID.MatchString(rt.key) {
				fail(w, 400, "invalid_id")
				return
			}
			raw = body.Name
		} else {
			var body struct {
				Name json.RawMessage `json:"name"`
			}
			if !adminJSON(w, r, &body) {
				return
			}
			if body.Name == nil {
				fail(w, 400, "invalid_input")
				return
			}
			raw = body.Name
		}
		if raw != nil {
			value, ok := readName(raw, true)
			if !ok {
				fail(w, 400, "invalid_name")
				return
			}
			name = *value
		}
	}
	out, err := s.changeDevice(r, rt, name, creating)
	if err != nil {
		s.adminError(w, err)
		return
	}
	status := 200
	if creating {
		status = 201
	}
	reply(w, status, out)
}

func (s *Server) changeDevice(r *http.Request, rt adminRoute, name string, creating bool) (any, error) {
	ctx := r.Context()
	var access accessResult
	if creating || rt.endpoint == "devices/reset" {
		access = s.accessTLS(ctx, r.Host)
	}
	s.authMu.Lock()
	defer s.authMu.Unlock()
	id := rt.key
	now := time.Now()
	out := mutation{}
	var err error
	switch {
	case creating:
		out.Secret = store.NewSecret()
		err = s.db.CreateDevice(ctx, id, name, out.Secret, now.UnixMilli())
		if err == nil {
			s.log.Info("admin_device_created", "id", id)
		}
	case rt.endpoint == "devices/reset":
		out.Secret = store.NewSecret()
		err = s.db.ResetDevice(ctx, id, out.Secret)
		if err == nil {
			s.log.Info("admin_device_reset", "id", id)
		}
	case rt.endpoint == "devices/revoke":
		var dropped []store.Drop
		dropped, err = s.db.RevokeDevice(ctx, id, now.UnixMilli())
		if err == nil {
			s.logDrops(dropped)
			s.log.Info("admin_device_revoked", "id", id, "dropped", len(dropped))
		}
	default:
		err = s.db.RenameDevice(ctx, id, name)
		if err == nil {
			s.log.Info("admin_device_renamed", "id", id)
		}
	}
	if err != nil {
		return mutation{}, err
	}
	rotated := rt.endpoint == "devices/reset" || rt.endpoint == "devices/revoke"
	if rotated {
		s.links.invalidate(id)
	}
	err = s.reload()
	if sl := s.slot(id, false); sl != nil && rotated {
		sl.mu.Lock()
		for ss := range sl.sessions {
			ss.cancel(errRevoked)
		}
		sl.active = nil
		sl.mu.Unlock()
	}
	if err != nil {
		return mutation{}, err
	}
	list, err := s.deviceList(ctx, false, id, now)
	if err != nil {
		return mutation{}, err
	}
	out.Item = list[0]
	if out.Secret != "" {
		var pin *string
		if access.TLS != nil && *access.TLS == "pinned" {
			pin = new(s.cfg.Pin)
		}
		var offer *packageOffer
		if access.Error == nil {
			offer = s.offerPackage(r, id, out.Secret, pin)
		}
		return struct {
			mutation
			Access    accessResult  `json:"access"`
			ServerPin *string       `json:"server_pin"`
			Package   *packageOffer `json:"package"`
		}{out, access, pin, offer}, nil
	}
	return out, nil
}
