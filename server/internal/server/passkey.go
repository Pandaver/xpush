package server

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"xpush/server/internal/store"
)

const (
	loginChallenge        byte = 1
	registrationChallenge byte = 2
	challengeLifetime          = 5 * time.Minute
	maxPasskeys                = 20
	flagUP                byte = 0x01
	flagUV                byte = 0x04
	flagBE                byte = 0x08
	flagBS                byte = 0x10
	flagAT                byte = 0x40
)

var rawURL = base64.RawURLEncoding.Strict()

type challengeStore struct {
	key  [32]byte
	used map[string]int64
}

func hostname(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		return h
	}
	return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
}

var domainLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

func rpID(host string) string {
	rp := strings.TrimSuffix(strings.ToLower(hostname(host)), ".")
	if _, err := netip.ParseAddr(rp); err == nil || rp == "" || len(rp) > 253 {
		return ""
	}
	for _, label := range strings.Split(rp, ".") {
		if !domainLabel.MatchString(label) {
			return ""
		}
	}
	return rp
}

func (s *challengeStore) tag(prefix []byte, rp, binding string) []byte {
	mac := hmac.New(sha256.New, s.key[:])
	mac.Write(prefix)
	mac.Write([]byte(rp))
	mac.Write([]byte(binding))
	return mac.Sum(nil)[:16]
}

// Challenge timestamps are milliseconds since startup in the monotonic clock domain.
func (s *Server) challengeTime() time.Duration { return time.Since(s.started) }

func (s *challengeStore) issue(kind byte, rp, binding string, now time.Duration) string {
	data := make([]byte, 25, 41)
	data[0] = kind
	binary.BigEndian.PutUint64(data[1:9], uint64((now + challengeLifetime).Milliseconds()))
	rand.Read(data[9:])
	return rawURL.EncodeToString(append(data, s.tag(data, rp, binding)...))
}

func (s *challengeStore) validate(challenge string, kind byte, rp, binding string, now time.Duration) (int64, bool) {
	data, err := rawURL.DecodeString(challenge)
	if err != nil || len(data) != 41 || rawURL.EncodeToString(data) != challenge || data[0] != kind {
		return 0, false
	}
	expiry := int64(binary.BigEndian.Uint64(data[1:9]))
	if _, used := s.used[challenge]; used || expiry <= now.Milliseconds() || !hmac.Equal(data[25:], s.tag(data[:25], rp, binding)) {
		return 0, false
	}
	return expiry, true
}

func (s *challengeStore) consume(challenge string, expiry int64, now time.Duration) {
	for used, until := range s.used {
		if until <= now.Milliseconds() {
			delete(s.used, used)
		}
	}
	s.used[challenge] = expiry
}

func (s *Server) loginOptions(w http.ResponseWriter, r *http.Request) {
	rp := rpID(r.Host)
	if rp == "" {
		fail(w, 400, "passkey_needs_domain")
		return
	}
	reply(w, 200, map[string]any{"rpId": rp, "challenge": s.challenges.issue(loginChallenge, rp, "", s.challengeTime()), "timeout": challengeLifetime.Milliseconds(), "userVerification": "required"})
}

type wireBytes []byte

func (b *wireBytes) UnmarshalJSON(raw []byte) error {
	var s inputString
	if err := s.UnmarshalJSON(raw); err != nil {
		return err
	}
	decoded, err := rawURL.DecodeString(s.value)
	if err != nil || rawURL.EncodeToString(decoded) != s.value {
		return errors.New("invalid base64url")
	}
	*b = decoded
	return nil
}

type credentialData struct {
	ID     wireBytes `json:"id"`
	Client wireBytes `json:"client_data"`
	Auth   wireBytes `json:"authenticator_data"`
}

func (d credentialData) complete() bool { return d.ID != nil && d.Client != nil && d.Auth != nil }

type assertionInput struct {
	credentialData
	Signature wireBytes `json:"signature"`
	Handle    wireBytes `json:"user_handle"`
}

func (d assertionInput) complete() bool {
	return d.credentialData.complete() && d.Signature != nil && d.Handle != nil
}

type registrationInput struct {
	credentialData
	Key        wireBytes `json:"public_key"`
	Algorithm  *int      `json:"algorithm"`
	Transports []string  `json:"transports"`
}

var transportName = regexp.MustCompile(`^[a-z-]{1,32}$`)

func (d *registrationInput) complete() bool {
	if !d.credentialData.complete() || d.Key == nil || d.Algorithm == nil || len(d.Transports) > 8 {
		return false
	}
	unique := []string{}
	for _, name := range d.Transports {
		if !transportName.MatchString(name) {
			return false
		}
		if !slices.Contains(unique, name) {
			unique = append(unique, name)
		}
	}
	d.Transports = unique
	return true
}

// Browser extensions may add client data fields. Read the defined fields by
// their exact names and reject duplicates to avoid ambiguous signed input.
func clientFields(raw []byte) (map[string]json.RawMessage, bool) {
	if !utf8.Valid(raw) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, false
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, false
		}
		name, ok := key.(string)
		if !ok || fields[name] != nil {
			return nil, false
		}
		var value json.RawMessage
		if dec.Decode(&value) != nil {
			return nil, false
		}
		fields[name] = value
	}
	_, err := dec.Token()
	return fields, err == nil && dec.Decode(new(any)) == io.EOF
}

func (c *securityCall) badPasskey(register bool) error {
	if register {
		return denied(400, "bad_passkey")
	}
	c.login.fail(c.ip, time.Now(), c.log)
	return denied(401, "bad_passkey")
}

func (c *securityCall) checkClient(raw []byte, rp string, register bool) (string, int64, error) {
	fields, ok := clientFields(raw)
	if !ok {
		return "", 0, c.badPasskey(register)
	}
	kind, binding, typ := loginChallenge, "", "webauthn.get"
	if register {
		kind, binding, typ = registrationChallenge, cookieHash(c.r), "webauthn.create"
	}
	var challenge string
	if json.Unmarshal(fields["challenge"], &challenge) != nil {
		return "", 0, denied(400, "bad_challenge")
	}
	now := c.challengeTime()
	expiry, valid := c.challenges.validate(challenge, kind, rp, binding, now)
	if !valid {
		return "", 0, denied(400, "bad_challenge")
	}
	if register {
		c.challenges.consume(challenge, expiry, now)
	}
	var origin, actualType string
	expected := "https://" + strings.TrimSuffix(strings.ToLower(c.r.Host), ":443")
	validType := json.Unmarshal(fields["type"], &actualType) == nil && actualType == typ
	validOrigin := json.Unmarshal(fields["origin"], &origin) == nil && origin == expected
	crossOrigin := fields["crossOrigin"]
	if !validType || !validOrigin || fields["topOrigin"] != nil || (crossOrigin != nil && string(crossOrigin) != "false") {
		return "", 0, c.badPasskey(register)
	}
	return challenge, expiry, nil
}

func checkAuth(data []byte, rp string) (flags byte, count uint32, ok bool) {
	hash := sha256.Sum256([]byte(rp))
	if len(data) < 37 || !bytes.Equal(data[:32], hash[:]) {
		return
	}
	flags = data[32]
	return flags, binary.BigEndian.Uint32(data[33:37]), flags&(flagUP|flagUV) == flagUP|flagUV && (flags&flagBS == 0 || flags&flagBE != 0)
}

func registeredID(auth, id []byte) bool {
	if len(auth) < 55 {
		return false
	}
	n := int(binary.BigEndian.Uint16(auth[53:55]))
	return n >= 1 && n <= 1023 && n <= len(auth)-55 && bytes.Equal(auth[55:55+n], id)
}

func publicKey(der []byte, algorithm int) crypto.PublicKey {
	pub, err := x509.ParsePKIXPublicKey(der)
	if err != nil {
		return nil
	}
	switch k := pub.(type) {
	case *ecdsa.PublicKey:
		if algorithm == -7 && k.Curve == elliptic.P256() {
			return k
		}
	case ed25519.PublicKey:
		if algorithm == -8 {
			return k
		}
	case *rsa.PublicKey:
		if algorithm == -257 && k.N.BitLen() >= 2048 && k.N.BitLen() <= 4096 {
			return k
		}
	}
	return nil
}

func validSignature(k store.Passkey, a assertionInput) bool {
	clientHash := sha256.Sum256(a.Client)
	message := append(slices.Clone([]byte(a.Auth)), clientHash[:]...)
	digest := sha256.Sum256(message)
	switch pub := publicKey(k.PublicKey, k.Algorithm).(type) {
	case *ecdsa.PublicKey:
		return ecdsa.VerifyASN1(pub, digest[:], a.Signature)
	case ed25519.PublicKey:
		return ed25519.Verify(pub, message, a.Signature)
	case *rsa.PublicKey:
		return rsa.VerifyPKCS1v15(pub, crypto.SHA256, digest[:], a.Signature) == nil
	}
	return false
}

func (c *securityCall) passkeyOperation(rt adminRoute) error {
	if rt.endpoint == "passkey" {
		if c.r.Method == "DELETE" {
			c.event = "admin_passkey_deleted"
			c.logFields = []any{"id", rt.tokenID}
			return c.DeletePasskey(rt.tokenID)
		}
		item, err := c.RenamePasskey(rt.tokenID, c.req.name)
		c.body = map[string]any{"item": item}
		c.status = 200
		return err
	}
	rp := rpID(c.r.Host)
	if rp == "" {
		return denied(400, "passkey_needs_domain")
	}
	if rt.endpoint == "passkeys/options" {
		return c.registrationOptions(rp)
	}
	d := c.req.registration
	if _, _, err := c.checkClient(d.Client, rp, true); err != nil {
		return err
	}
	flags, count, ok := checkAuth(d.Auth, rp)
	if !ok || flags&flagAT == 0 || !registeredID(d.Auth, d.ID) || publicKey(d.Key, *d.Algorithm) == nil {
		return c.badPasskey(true)
	}
	keys, err := c.Passkeys()
	if err != nil {
		return err
	}
	for _, key := range keys {
		if bytes.Equal(key.CredentialID, d.ID) {
			return denied(409, "passkey_exists")
		}
	}
	if len(keys) >= maxPasskeys {
		return denied(409, "too_many_passkeys")
	}
	item := store.Passkey{
		Name: c.req.name, RPID: rp, Created: time.Now().UnixMilli(), BackupEligible: flags&flagBE != 0,
		CredentialID: d.ID, PublicKey: d.Key, Algorithm: *d.Algorithm, SignCount: count, Transports: d.Transports,
	}
	if err := c.AddPasskey(&item); err != nil {
		return err
	}
	c.status = 201
	c.body = map[string]any{"item": item}
	c.event = "admin_passkey_added"
	c.logFields = []any{"id", item.ID, "name", item.Name}
	return nil
}

func (c *securityCall) registrationOptions(rp string) error {
	keys, err := c.Passkeys()
	if err != nil {
		return err
	}
	if err := c.verifySecondFactor(); err != nil {
		return err
	}
	var candidate [16]byte
	rand.Read(candidate[:])
	handle, err := c.EnsureUserHandle(rawURL.EncodeToString(candidate[:]))
	if err != nil {
		return err
	}
	exclude := []map[string]any{}
	for _, k := range keys {
		if k.RPID == rp {
			exclude = append(exclude, map[string]any{"type": "public-key", "id": rawURL.EncodeToString(k.CredentialID), "transports": k.Transports})
		}
	}
	c.status = 200
	c.body = map[string]any{
		"challenge":              c.challenges.issue(registrationChallenge, rp, cookieHash(c.r), c.challengeTime()),
		"rp":                     map[string]string{"id": rp, "name": "XPush"},
		"user":                   map[string]string{"id": handle, "name": "admin", "displayName": "XPush 管理员"},
		"pubKeyCredParams":       []map[string]any{{"type": "public-key", "alg": -7}, {"type": "public-key", "alg": -8}, {"type": "public-key", "alg": -257}},
		"timeout":                challengeLifetime.Milliseconds(),
		"attestation":            "none",
		"authenticatorSelection": map[string]any{"residentKey": "required", "requireResidentKey": true, "userVerification": "required"},
		"excludeCredentials":     exclude,
	}
	return nil
}

func (c *securityCall) passkeyLogin() error {
	c.method = "passkey"
	rp := rpID(c.r.Host)
	if rp == "" {
		return denied(400, "passkey_needs_domain")
	}
	if err := c.checkLimits(time.Now()); err != nil {
		return err
	}
	d := c.req.assertion
	challenge, expiry, err := c.checkClient(d.Client, rp, false)
	if err != nil {
		return err
	}
	k, err := c.Credential(d.ID, rp)
	if errors.Is(err, sql.ErrNoRows) {
		return c.badPasskey(false)
	}
	if err != nil {
		return err
	}
	flags, count, ok := checkAuth(d.Auth, rp)
	if !ok || flags&flagAT != 0 || (flags&flagBE != 0) != k.BackupEligible {
		return c.badPasskey(false)
	}
	handle, err := c.UserHandle()
	if err != nil {
		return err
	}
	if len(d.Handle) == 0 || !hmac.Equal([]byte(rawURL.EncodeToString(d.Handle)), []byte(handle)) || !validSignature(k, *d) {
		return c.badPasskey(false)
	}
	if (count != 0 || k.SignCount != 0) && count <= k.SignCount {
		c.log.Warn("admin_passkey_counter", "id", k.ID, "ip", c.ip)
		return c.badPasskey(false)
	}
	now := time.Now().UnixMilli()
	if err := c.UsePasskey(k.ID, count, now); err != nil {
		return err
	}
	value, session := c.newAdminSession(c.r, c.password.tag)
	session.Method = c.method
	session.PasskeyID = &k.ID
	if err := c.StartSession(session); err != nil {
		return err
	}
	c.cookie = value
	c.clearAttempts = true
	c.usedChallenge = challenge
	c.challengeExpiry = expiry
	return nil
}
