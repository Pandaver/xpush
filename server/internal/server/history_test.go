package server

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"xpush/server/internal/protocol"
	"xpush/server/internal/store"
)

func TestAdminHistory(t *testing.T) {
	a := newAdmin(t)
	const path = "/admin/api/history"
	errorCode(t, a.call(t, "GET", path, "", 401).Body.Bytes(), "unauthorized")
	a.signIn(t)
	errorCode(t, a.call(t, "GET", path+"?state=unknown", "", 400).Body.Bytes(), "invalid_state")
	now := time.Now()
	ts := now.UnixMilli()
	add := func(device, pkg string, at, expires int64) store.Receipt {
		t.Helper()
		r, err := a.app.db.Enqueue(t.Context(), device, 0, protocol.Message{Op: "post", To: pkg}, "", "", at, expires, 100)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	add("two", "com.old", now.AddDate(0, 0, -8).UnixMilli(), ts-1)
	for _, reason := range []string{"", "no_package"} {
		r := add("one", "com.a", ts-5, ts+60000)
		if _, err := a.app.db.Ack(t.Context(), "one", r.Seqs["one"], reason, ts); err != nil {
			t.Fatal(err)
		}
	}
	r := add("one", "com.b", ts-3, ts+60000)
	if _, err := a.app.db.Recall(t.Context(), r.ID, store.TokenAuth{}, now, 100); err != nil {
		t.Fatal(err)
	}
	add("one", "com.b", ts-2, ts-2)
	add("one", "com.a", ts, ts+60000)
	add("two", "com.b", ts, ts+60000)
	add("two", "com.b", ts, ts+60000)
	add("two", "com.b", ts, ts+60000)
	for _, tc := range []struct {
		query string
		page  int64
		size  int
		total int64
		rows  string
	}{
		{"", 1, 20, 8, "one5 two4 two3 two2 one4 one3 one2 one1"},
		{"?size=3&page=2", 2, 3, 8, "two2 one4 one3"},
		{"?size=3&page=3", 3, 3, 8, "one2 one1"},
		{"?size=3&page=4", 4, 3, 8, ""},
		{"?page=9223372036854775807&size=200", 9223372036854775807, 100, 8, ""},
		{"?state=failed", 1, 20, 1, "one2"},
		{"?state=recalled", 1, 20, 1, "one3"},
		{"?state=dropped", 1, 20, 1, "one4"},
		{"?state=delivered", 1, 20, 1, "one1"},
		{"?state=pending", 1, 20, 4, "one5 two4 two3 two2"},
		{"?device=two", 1, 20, 3, "two4 two3 two2"},
		{"?pkg=com.a", 1, 20, 3, "one5 one2 one1"},
		{"?device=one&state=pending&pkg=com.a", 1, 20, 1, "one5"},
		{"?device=two&state=pending&pkg=com.a", 1, 20, 0, ""},
	} {
		t.Run(tc.query, func(t *testing.T) {
			h := decode[store.HistoryPage](t, a.call(t, "GET", path+tc.query, "", 200).Body.Bytes())
			var keys []string
			for _, r := range h.Items {
				keys = append(keys, fmt.Sprintf("%s%d", r.Device, r.Seq))
			}
			if h.Items == nil || strings.Join(keys, " ") != tc.rows || h.Page != tc.page || h.Size != tc.size || h.Total != tc.total ||
				h.RetentionDays != 7 || !slices.Equal(h.Packages, []string{"com.a", "com.b"}) {
				t.Fatalf("history %+v, rows %v", h, keys)
			}
		})
	}
	o := decode[struct{ Recent []store.Recent }](t, a.call(t, "GET", "/admin/api/overview", "", 200).Body.Bytes())
	first := decode[store.HistoryPage](t, a.call(t, "GET", path+"?size=6", "", 200).Body.Bytes())
	if len(o.Recent) != 6 || !reflect.DeepEqual(o.Recent, first.Items) {
		t.Fatal(o.Recent, first.Items)
	}
}

func TestHelloClientReports(t *testing.T) {
	a := newAdmin(t)
	a.signIn(t)
	connect := func(client any) {
		t.Helper()
		c := a.dial(t)
		f := map[string]any{"t": "hello", "v": 1, "ack": 0}
		if client != nil {
			f["client"] = client
		}
		sendFrame(t, c, f)
		read(t, c, "hello_ok")
	}
	clients := func() json.RawMessage {
		t.Helper()
		var result json.RawMessage
		for _, path := range []string{"/api/devices", "/admin/api/devices", "/admin/api/overview"} {
			var data []byte
			if path == "/api/devices" {
				data = a.request(t, "GET", path, a.api, "", nil, 200)
			} else {
				data = a.call(t, "GET", path, "", 200).Body.Bytes()
			}
			list := decode[struct {
				Devices []struct {
					ID     string
					Client json.RawMessage
				}
			}](t, data)
			if len(list.Devices) != 2 || list.Devices[0].ID != "one" || string(list.Devices[1].Client) != "null" || list.Devices[0].Client == nil {
				t.Fatal(path, list.Devices)
			}
			if result != nil && string(result) != string(list.Devices[0].Client) {
				t.Fatal("different device reports", path)
			}
			result = list.Devices[0].Client
		}
		return result
	}
	for _, bad := range []any{nil, false, "broken", []any{}, map[string]any{"version": "v?", "model": false, "sdk": 1001}} {
		connect(bad)
		if got := string(clients()); got != "null" {
			t.Fatal(got)
		}
	}
	connect(map[string]any{"version": "0.9.0", "brand": "Xiao\u0000mi", "model": strings.Repeat("界", 70), "android": "16", "sdk": 36, "root": "kernelsu"})
	raw := clients()
	c := decode[store.ClientInfo](t, raw)
	if c.Version != "0.9.0" || c.Brand != "Xiaomi" || c.Model != strings.Repeat("界", 64) || c.Android != "16" || c.SDK == nil || *c.SDK != 36 || c.Root != "kernelsu" || c.SeenAt <= 0 {
		t.Fatal(c)
	}
	for _, value := range []any{nil, 42, map[string]any{"sdk": -1}} {
		connect(value)
		if string(clients()) != string(raw) {
			t.Fatal("lost last report")
		}
	}
	for _, sdk := range []any{"36", 0.5, -1, 1001, nil, 0, 1000} {
		connect(map[string]any{"version": strings.Repeat("a", 33), "sdk": sdk, "model": "ok", "android": false, "brand": 27})
		c := decode[store.ClientInfo](t, clients())
		n, integer := sdk.(int)
		valid := integer && n >= 0 && n <= 1000
		if c.Version != "" || c.Brand != "" || c.Android != "" || c.Model != "ok" || (c.SDK != nil) != valid || (valid && *c.SDK != n) {
			t.Fatal(sdk, c)
		}
	}
}
