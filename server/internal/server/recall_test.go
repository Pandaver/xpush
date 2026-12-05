package server

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"xpush/server/internal/store"
)

func TestRecallSelectorsAndAuthorization(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	limited := decode[tokenResult](t, a.call(t, "POST", "/admin/api/tokens", `{"name":"limited","packages":["com.allowed"]}`, 201).Body.Bytes())
	for _, body := range []string{`{}`, `{"id":"x","to":"com.app"}`, `{"id":"x","collapse_id":"key"}`, `{"id":""}`} {
		errorCode(t, a.request(t, "POST", "/api/cancel", a.api, "application/json", []byte(body), 400), "invalid_cancel")
	}
	send := func(pkg string) string {
		r := decode[store.Receipt](t, a.json(t, "/api/send", map[string]string{"to": pkg, "title": "test", "device": "one"}, 200))
		return r.ID
	}
	other := send("com.other")
	for _, id := range []string{other, "unknown"} {
		errorCode(t, a.request(t, "POST", "/api/cancel", limited.Token, "application/x-www-form-urlencoded", []byte("id="+id), 404), "unknown_id")
	}
	allowed := send("com.allowed")
	res := decode[store.RecallReceipt](t, a.request(t, "POST", "/api/cancel", limited.Token, "application/x-www-form-urlencoded", []byte("id="+allowed), 200))
	if res.ID != allowed || res.Devices["one"] != "removed" {
		t.Fatal(res)
	}
	body := fmt.Sprintf(`{"id":%q}`, other)
	a.call(t, "POST", "/admin/api/cancel", body, 403, func(r *http.Request) { r.Header.Del("X-XPush-Admin") })
	a.call(t, "POST", "/admin/api/cancel", body, 403, func(r *http.Request) { r.Header.Set("Origin", "https://other.example") })
	a.call(t, "POST", "/api/cancel", body, 404, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+limited.Token) })
	// The admin session cookie is scoped to /admin; the public API takes tokens only.
	a.call(t, "POST", "/api/cancel", body, 401)
	for range 2 {
		res := decode[store.RecallReceipt](t, a.call(t, "POST", "/admin/api/cancel", body, 200).Body.Bytes())
		if res.ID != other || res.Devices["one"] != "removed" {
			t.Fatal(res)
		}
	}
}

func TestDeliverySkipsRecalledSelection(t *testing.T) {
	f := setup(t, 100)
	first := decode[store.Receipt](t, f.json(t, "/api/send", map[string]string{"to": "com.app", "title": "first"}, 200))
	d, _, err := f.app.db.Next(t.Context(), "one", 0, time.Now().UnixMilli())
	if err != nil || d.Seq != first.Seqs["one"] {
		t.Fatal(d, err)
	}
	r := decode[store.RecallReceipt](t, f.json(t, "/api/cancel", map[string]string{"id": first.ID}, 200))
	if r.Devices["one"] != "removed" {
		t.Fatal(r)
	}
	// Race deterministically between Next and writeDelivery, without a writable socket.
	ss := &session{device: "one", ctx: t.Context()}
	if written, err := f.app.writeDelivery(ss, d); err != nil || written {
		t.Fatalf("wrote stale selection: %v %v", written, err)
	}

	conn := f.dial(t)
	hello(t, conn, "", 0)
	second := decode[store.Receipt](t, f.json(t, "/api/send", map[string]string{"to": "com.app", "title": "second"}, 200))
	post := read(t, conn, "msg")
	if post.Seq != second.Seqs["one"] || post.M.Title != "second" {
		t.Fatal(post)
	}
	r = decode[store.RecallReceipt](t, f.json(t, "/api/cancel", map[string]string{"id": second.ID}, 200))
	cmd := read(t, conn, "msg")
	if r.Devices["one"] != "recalled" || r.Devices["two"] != "removed" || cmd.M.Op != "cancel" || cmd.M.Ref != post.Seq || cmd.Seq != post.Seq+1 {
		t.Fatal(r, cmd)
	}
}
