package server

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"xpush/server/internal/config"
	"xpush/server/internal/store"
)

type authenticator struct {
	key crypto.Signer
	der []byte
	id  []byte
	alg int
}

func testCredential(t *testing.T, alg int) *authenticator {
	t.Helper()
	var key crypto.Signer
	var err error
	switch alg {
	case -7:
		key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	case -8:
		_, key, err = ed25519.GenerateKey(rand.Reader)
	case -257:
		key, err = rsa.GenerateKey(rand.Reader, 2048)
	}
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	return &authenticator{key, der, []byte(token()), alg}
}
func asJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
func testAuthData(rp string, flags byte, count uint32, id []byte) []byte {
	hash := sha256.Sum256([]byte(rp))
	data := append(hash[:], flags)
	data = binary.BigEndian.AppendUint32(data, count)
	if id != nil {
		data = append(data, make([]byte, 16)...)
		data = binary.BigEndian.AppendUint16(data, uint16(len(id)))
		data = append(data, id...)
	}
	return data
}

type options struct {
	Challenge string
	User      struct{ ID string }
	Exclude   []any `json:"excludeCredentials"`
}

func regOptions(t *testing.T, a *adminClient, host string) options {
	t.Helper()
	w := a.call(t, "POST", adminBase+"passkeys/options", identityBody(a.password, ""), 200, asHost(host))
	return decode[options](t, w.Body.Bytes())
}
func getChallenge(t *testing.T, a *adminClient, host string) string {
	t.Helper()
	w := a.call(t, "POST", adminBase+"login-options", "", 200, asHost(host))
	if strings.Contains(w.Body.String(), "allowCredentials") {
		t.Fatal("credential disclosure")
	}
	return decode[options](t, w.Body.Bytes()).Challenge
}
func testClientData(t *testing.T, challenge, host, typ string) map[string]any {
	return map[string]any{"challenge": challenge, "origin": "https://" + strings.ToLower(strings.TrimSuffix(host, ":443")), "type": typ}
}
func (k *authenticator) registration(t *testing.T, challenge, host string) map[string]any {
	return map[string]any{"id": rawURL.EncodeToString(k.id), "client_data": rawURL.EncodeToString([]byte(asJSON(t, testClientData(t, challenge, host, "webauthn.create")))), "authenticator_data": rawURL.EncodeToString(testAuthData(rpID(host), 0x4d, 0, k.id)), "algorithm": k.alg, "public_key": rawURL.EncodeToString(k.der), "transports": []string{"internal", "internal", "hybrid"}}
}
func regBody(t *testing.T, cred map[string]any) string {
	return asJSON(t, map[string]any{"name": "Test key", "credential": cred})
}
func (k *authenticator) assertion(t *testing.T, client map[string]any, auth []byte, handle string) map[string]any {
	t.Helper()
	data := []byte(asJSON(t, client))
	h := sha256.Sum256(data)
	message := append(slices.Clone(auth), h[:]...)
	var hash crypto.Hash
	if k.alg != -8 {
		hash = crypto.SHA256
		digest := sha256.Sum256(message)
		message = digest[:]
	}
	sig, err := k.key.Sign(rand.Reader, message, hash)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"id": rawURL.EncodeToString(k.id), "client_data": rawURL.EncodeToString(data), "authenticator_data": rawURL.EncodeToString(auth), "user_handle": handle, "signature": rawURL.EncodeToString(sig)}
}
func assertBody(t *testing.T, assertion map[string]any) string {
	return asJSON(t, map[string]any{"passkey": assertion})
}

func TestPasskeyLifecycle(t *testing.T) {
	for _, tc := range []struct {
		host string
		alg  int
	}{{"PUSH.EXAMPLE:443", -7}, {"push.example:8443", -8}, {"push.example", -257}} {
		t.Run(fmt.Sprint(tc.alg), func(t *testing.T) {
			a := newAdmin(t)
			a.signIn(t)
			k := testCredential(t, tc.alg)
			opt := regOptions(t, a, tc.host)
			body := regBody(t, k.registration(t, opt.Challenge, tc.host))
			requestHost := func(r *http.Request) {
				r.Host = tc.host
				r.Header.Set("Origin", "https://"+strings.ToLower(strings.TrimSuffix(tc.host, ":443")))
			}
			w := a.call(t, "POST", adminBase+"passkeys", body, 201, requestHost)
			item := decode[struct{ Item store.Passkey }](t, w.Body.Bytes()).Item
			if item.ID <= 0 || item.RPID != "push.example" || item.LastUsed != nil || !item.BackupEligible {
				t.Fatal("registration item")
			}
			path := fmt.Sprintf("%spasskeys/%d", adminBase, item.ID)
			errorCode(t, a.call(t, "POST", adminBase+"passkeys", body, 400, requestHost).Body.Bytes(), "bad_challenge")
			again := regOptions(t, a, tc.host)
			if opt.User.ID != again.User.ID || len(again.Exclude) != 1 {
				t.Fatal("registration options changed")
			}
			errorCode(t, a.call(t, "POST", adminBase+"passkeys", regBody(t, k.registration(t, again.Challenge, tc.host)), 409, requestHost).Body.Bytes(), "passkey_exists")
			foreign := regOptions(t, a, "other.example")
			if len(foreign.Exclude) != 0 || foreign.User.ID != opt.User.ID {
				t.Fatal("cross-RP exclusion")
			}
			for _, name := range []string{"{} ", `{"name":null}`, `{"name":""}`} {
				errorCode(t, a.call(t, "PATCH", path, name, 400).Body.Bytes(), "invalid_name")
			}
			a.call(t, "PATCH", path, `{"name":"New name"}`, 200)
			a.call(t, "PATCH", adminBase+"passkeys/options", "{}", 405)
			for _, host := range []string{"127.0.0.1", "127.0.0.1:443", "::1", "[::1]", "[::1]:8443", ""} {
				errorCode(t, a.call(t, "POST", adminBase+"login-options", "", 400, asHost(host)).Body.Bytes(), "passkey_needs_domain")
			}
			b := *a
			b.cookie = nil
			assertion := func(host string, count uint32) string {
				challenge := getChallenge(t, &b, host)
				return assertBody(t, k.assertion(t, testClientData(t, challenge, host, "webauthn.get"), testAuthData(rpID(host), 0x0d, count, nil), opt.User.ID))
			}
			b.call(t, "POST", adminBase+"login", assertion("other.example", 0), 401, asHost("other.example"))
			for _, count := range []uint32{0, 0, 1, 5} {
				body := assertion(tc.host, count)
				w = b.call(t, "POST", adminBase+"login", body, 204, requestHost)
				b.cookie = w.Result().Cookies()[0]
				errorCode(t, b.call(t, "POST", adminBase+"login", body, 400, requestHost).Body.Bytes(), "bad_challenge")
			}
			for _, count := range []uint32{5, 0} {
				errorCode(t, b.call(t, "POST", adminBase+"login", assertion(tc.host, count), 401, requestHost).Body.Bytes(), "bad_passkey")
			}
			if !strings.Contains(a.logs.String(), "admin_passkey_counter") {
				t.Fatal("missing counter event")
			}
			w = b.call(t, "GET", adminBase+"security", "", 200)
			result := decode[struct {
				Session  store.SessionInfo
				Passkeys []store.Passkey
			}](t, w.Body.Bytes())
			if result.Session.Method != "passkey" || result.Session.PasskeyID == nil || *result.Session.PasskeyID != item.ID || result.Passkeys[0].LastUsed == nil || result.Passkeys[0].Name != "New name" {
				t.Fatal("incorrect session or credential metadata")
			}
			b.call(t, "DELETE", path, "", 204)
			b.call(t, "GET", adminBase+"session", "", 401)
			a.call(t, "GET", adminBase+"session", "", 200)
			a.call(t, "DELETE", path, "", 404)
		})
	}
}

func TestPasskeyValidation(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	const host = "push.example"
	k := testCredential(t, -7)
	opt := regOptions(t, a, host)
	optionsChallenge := func() string {
		return a.app.challenges.issue(registrationChallenge, host, config.Digest(a.cookie.Value), a.app.challengeTime())
	}
	for _, tc := range []struct {
		name   string
		mutate func(map[string]any)
		reason string
	}{
		{"missing public key", func(d map[string]any) { delete(d, "public_key") }, "invalid_input"},
		{"padded", func(d map[string]any) { d["id"] = "AA==" }, "invalid_input"},
		{"transport", func(d map[string]any) { d["transports"] = []string{"USB"} }, "invalid_input"},
		{"too many transports", func(d map[string]any) { d["transports"] = make([]string, 9) }, "invalid_input"},
		{"wrong algorithm", func(d map[string]any) { d["algorithm"] = -8 }, "bad_passkey"},
		{"wrong ID", func(d map[string]any) { d["id"] = "AA" }, "bad_passkey"},
		{"bound", func(d map[string]any) {
			auth := testAuthData(host, 0x4d, 0, k.id)
			auth[53] = 0xff
			d["authenticator_data"] = rawURL.EncodeToString(auth)
		}, "bad_passkey"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			challenge := optionsChallenge()
			d := k.registration(t, challenge, host)
			tc.mutate(d)
			errorCode(t, a.call(t, "POST", adminBase+"passkeys", regBody(t, d), 400).Body.Bytes(), tc.reason)
			if tc.reason == "bad_passkey" {
				errorCode(t, a.call(t, "POST", adminBase+"passkeys", regBody(t, k.registration(t, challenge, host)), 400).Body.Bytes(), "bad_challenge")
			}
		})
	}
	for _, flag := range []byte{0x4c, 0x48, 0x0d, 0x55} {
		d := k.registration(t, optionsChallenge(), host)
		d["authenticator_data"] = rawURL.EncodeToString(testAuthData(host, flag, 0, k.id))
		errorCode(t, a.call(t, "POST", adminBase+"passkeys", regBody(t, d), 400).Body.Bytes(), "bad_passkey")
	}
	for _, tc := range []struct {
		kind     byte
		rp, bind string
		now      time.Duration
	}{{loginChallenge, host, "", 0}, {registrationChallenge, host, "other session", 0}, {registrationChallenge, "other.example", config.Digest(a.cookie.Value), 0}, {registrationChallenge, host, config.Digest(a.cookie.Value), -challengeLifetime}} {
		challenge := a.app.challenges.issue(tc.kind, tc.rp, tc.bind, tc.now)
		errorCode(t, a.call(t, "POST", adminBase+"passkeys", regBody(t, k.registration(t, challenge, host)), 400).Body.Bytes(), "bad_challenge")
	}
	p384, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []struct {
		pub any
		alg int
	}{{p384.Public(), -7}, {small.Public(), -257}} {
		der, err := x509.MarshalPKIXPublicKey(p.pub)
		if err != nil {
			t.Fatal(err)
		}
		d := k.registration(t, optionsChallenge(), host)
		d["algorithm"] = p.alg
		d["public_key"] = rawURL.EncodeToString(der)
		errorCode(t, a.call(t, "POST", adminBase+"passkeys", regBody(t, d), 400).Body.Bytes(), "bad_passkey")
	}
	a.call(t, "POST", adminBase+"passkeys", regBody(t, k.registration(t, opt.Challenge, host)), 201)
	challenge := getChallenge(t, a, host)
	client := testClientData(t, challenge, host, "webauthn.get")
	auth := testAuthData(host, 0x09, 0, nil) // user present, not verified
	bad := func(d map[string]any) {
		t.Helper()
		errorCode(t, a.call(t, "POST", adminBase+"login", assertBody(t, d), 401, peer(len(a.app.login.global)+2)).Body.Bytes(), "bad_passkey")
	}
	for _, origin := range []string{"https://push.example/", "https://u@push.example", "http://push.example", "https://PUSH.example", "https://push.example:443"} {
		v := maps.Clone(client)
		v["origin"] = origin
		bad(k.assertion(t, v, auth, opt.User.ID))
	}
	for field, val := range map[string]any{"crossOrigin": true, "topOrigin": nil, "type": "webauthn.create"} {
		v := maps.Clone(client)
		v[field] = val
		bad(k.assertion(t, v, auth, opt.User.ID))
	}
	for _, data := range [][]byte{auth[:36], testAuthData("other.example", 0x0d, 0, nil), testAuthData(host, 5, 0, nil), testAuthData(host, 0x15, 0, nil), testAuthData(host, 0x0c, 0, nil), testAuthData(host, 0x08, 0, nil)} {
		bad(k.assertion(t, client, data, opt.User.ID))
	}
	for _, handle := range []string{"", "AA"} {
		bad(k.assertion(t, client, auth, handle))
	}
	d := k.assertion(t, client, auth, opt.User.ID)
	d["signature"] = "AA"
	bad(d)
	d["client_data"] = rawURL.EncodeToString([]byte{0xff})
	bad(d)
	d = k.assertion(t, client, auth, opt.User.ID)
	a.call(t, "POST", adminBase+"login", assertBody(t, d), 204)
}

func raceRequests(t *testing.T, a *adminClient, path string, bodies [2]string, want [2]int) {
	t.Helper()
	var wg sync.WaitGroup
	var statuses [2]int
	start := make(chan struct{})
	for i := range bodies {
		wg.Go(func() {
			r := httptest.NewRequest("POST", "https://push.example"+adminBase+path, strings.NewReader(bodies[i]))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("X-XPush-Admin", "1")
			if a.cookie != nil {
				r.AddCookie(a.cookie)
			}
			w := httptest.NewRecorder()
			<-start
			a.app.ServeHTTP(w, r)
			statuses[i] = w.Code
		})
	}
	close(start)
	wg.Wait()
	slices.Sort(statuses[:])
	if statuses != want {
		t.Fatal("concurrent responses", statuses, want)
	}
}
func TestPasskeyConcurrencyAndCapacity(t *testing.T) {
	const host = "push.example"
	a := newAdmin(t)
	a.signIn(t)
	k := testCredential(t, -8)
	opt := regOptions(t, a, host)
	body := regBody(t, k.registration(t, opt.Challenge, host))
	raceRequests(t, a, "passkeys", [2]string{body, body}, [2]int{201, 400})
	// Pre-fill to 19 before issuing two independent registration challenges.
	err := a.app.db.AdminTransaction(t.Context(), func(tx *store.AdminTx) error {
		for i := 0; i < 18; i++ {
			if err := tx.AddPasskey(&store.Passkey{RPID: host, CredentialID: []byte{byte(i)}, PublicKey: k.der}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var bodies [2]string
	for i := range bodies {
		candidate := testCredential(t, -8)
		o := regOptions(t, a, host)
		bodies[i] = regBody(t, candidate.registration(t, o.Challenge, host))
	}
	raceRequests(t, a, "passkeys", bodies, [2]int{201, 409})
	e := enroll(t, a)
	errorCode(t, a.call(t, "POST", adminBase+"passkeys/options", identityBody(a.password, e.codes[0]), 409).Body.Bytes(), "too_many_passkeys")
	// The rejected request must leave the recovery code available.
	b := *a
	b.cookie = nil
	b.call(t, "POST", adminBase+"login", identityBody(a.password, e.codes[0]), 200)
	for i := range 10 {
		b.call(t, "POST", adminBase+"login", identityBody(a.password, "wrong"), 401, peer(40+i))
	}
	b.call(t, "POST", adminBase+"login", identityBody(a.password, e.codes[1]), 429, peer(60))
	challenge := getChallenge(t, &b, host)
	body = assertBody(t, k.assertion(t, testClientData(t, challenge, host, "webauthn.get"), testAuthData(host, 0x0d, 0, nil), opt.User.ID))
	raceRequests(t, &b, "login", [2]string{body, body}, [2]int{204, 400})
}

func TestChallengeExpiryAndReplayCleanup(t *testing.T) {
	a := newAdmin(t)
	const rp = "push.example"
	before := a.app.challengeTime()
	challenge := getChallenge(t, a, rp)
	now := a.app.challengeTime()
	challenges := &a.app.challenges
	expiry, ok := challenges.validate(challenge, loginChallenge, rp, "", now)
	if !ok || expiry < (before+challengeLifetime).Milliseconds() || expiry > (now+challengeLifetime).Milliseconds() {
		t.Fatal("expiry is outside the process-relative validity window")
	}
	deadline := time.Duration(expiry) * time.Millisecond
	challenges.consume(challenge, expiry, now)
	if _, ok := challenges.validate(challenge, loginChallenge, rp, "", deadline-time.Millisecond); ok {
		t.Fatal("replay accepted before cleanup")
	}
	next := challenges.issue(loginChallenge, rp, "", deadline)
	nextExpiry, ok := challenges.validate(next, loginChallenge, rp, "", deadline)
	if !ok {
		t.Fatal("new challenge rejected")
	}
	challenges.consume(next, nextExpiry, deadline)
	if _, ok := challenges.used[challenge]; ok {
		t.Fatal("expired replay entry retained")
	}
	if _, ok := challenges.validate(challenge, loginChallenge, rp, "", deadline); ok {
		t.Fatal("expired challenge accepted after cleanup")
	}
}
