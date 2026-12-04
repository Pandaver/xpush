package server

import (
	"bytes"
	"mime/multipart"
	"strings"
	"testing"
	"time"

	"xpush/server/internal/protocol"
)

func TestValidation(t *testing.T) {
	f := setup(t, 200)
	valid := map[string]any{"to": "App_1._2", "title": strings.Repeat("界", 256), "body": strings.Repeat("界", 4096), "link": strings.Repeat("界", 2048), "channel": strings.Repeat("界", 40), "collapse_id": strings.Repeat("界", 64), "user_id": 999, "importance": "low", "ttl": 0}
	f.json(t, "/api/send", valid, 200)
	var form bytes.Buffer
	multi := multipart.NewWriter(&form)
	for key, value := range map[string]string{"to": "com.example", "title": "上传完成", "user_id": "999"} {
		if err := multi.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := multi.Close(); err != nil {
		t.Fatal(err)
	}
	f.request(t, "POST", "/api/send", f.api, multi.FormDataContentType(), form.Bytes(), 200)
	for _, tc := range []struct {
		k string
		v any
	}{
		{"title", ""}, {"to", "single"}, {"to", "bad-name.pkg"}, {"to", "3bad.pkg"}, {"to", "ab.c\n"},
		{"title", strings.Repeat("界", 257)}, {"body", strings.Repeat("界", 4097)}, {"channel", strings.Repeat("界", 41)}, {"link", strings.Repeat("界", 2049)}, {"collapse_id", strings.Repeat("界", 65)},
		{"importance", "urgent"}, {"icon", "no/such"}, {"icon", "missing"}, {"small_icon", "missing"}, {"device", "other"}, {"user_id", -1}, {"user_id", 0.5}, {"ttl", -1}, {"ttl", int64(1 << 62)},
	} {
		in := map[string]any{"to": "com.example", "title": "Test", tc.k: tc.v}
		f.json(t, "/api/send", in, 400)
	}
	f.json(t, "/api/cancel", map[string]string{"to": "com.example"}, 400)
	f.request(t, "POST", "/api/send", f.api, "application/json", []byte("{}{}"), 400)
	f.request(t, "POST", "/api/send", f.api, "application/x-www-form-urlencoded", []byte("to=com.example&title=a&title=b"), 400)
	f.request(t, "POST", "/api/send", f.api, "application/x-www-form-urlencoded", []byte("to=com.example&title=a&ttl=abc"), 400)
	f.request(t, "POST", "/api/send", f.api, "text/plain", nil, 415)
	f.request(t, "GET", "/api/send", f.api, "", nil, 405)
	f.request(t, "POST", "/api/send", f.api, "application/json", bytes.Repeat([]byte{' '}, (128<<10)+1), 413)
}

func TestIconValidation(t *testing.T) {
	f := setup(t, 120)
	pic := pngBytes(t, 512, 512)
	f.request(t, "PUT", "/api/icons/"+strings.Repeat("A", 64), f.api, "image/png", pic, 200)
	for _, name := range []string{"", "bad%20name", "a/b", strings.Repeat("a", 65)} {
		f.request(t, "PUT", "/api/icons/"+name, f.api, "image/png", pic, 400)
	}
	for _, bad := range [][]byte{[]byte("no png"), pngBytes(t, 513, 1), pngBytes(t, 1, 513), pic[:40]} {
		f.request(t, "PUT", "/api/icons/x", f.api, "image/png", bad, 400)
	}
	f.request(t, "PUT", "/api/icons/x", f.api, "image/png", make([]byte, (64<<10)+1), 413)
}

func TestProtocolRejectsMalformedFrames(t *testing.T) {
	f := setup(t, 100)
	for _, first := range []map[string]any{{"t": "p"}, {"t": "hello", "v": 2, "ack": 0}, {"t": "hello", "v": 1}, {"t": "hello", "v": 1, "ack": -1}} {
		c := f.dial(t)
		sendFrame(t, c, first)
		var v frame
		if err := protocol.Read(t.Context(), c, 3*time.Second, &v); err == nil {
			t.Fatal("accepted", first)
		}
	}
	for _, bad := range []map[string]any{{"t": "ack", "seq": 1}, {"t": "ack"}, {"t": "unknown"}, {"t": "icon", "sha": "bad"}} {
		c := f.dial(t)
		hello(t, c, "", 0)
		sendFrame(t, c, bad)
		var v frame
		if err := protocol.Read(t.Context(), c, 3*time.Second, &v); err == nil {
			t.Fatal("accepted", bad)
		}
	}
}
