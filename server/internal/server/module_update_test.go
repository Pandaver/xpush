package server

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func entryText(t *testing.T, f *zip.File) string {
	t.Helper()
	r, err := f.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestPublicModule(t *testing.T) {
	a := packageAdmin(t)
	a.app.cfg.BuiltinModulePath = filepath.Join(t.TempDir(), "missing.zip")
	a.app.dialContext = func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("public module request dialed out")
		return nil, nil
	}
	const host = "Push.example:8443"
	paths := []string{"/module/update.json", "/module/update.zip", "/module/changelog.md"}
	for _, path := range paths {
		a.call(t, "GET", path, "", 404)
	}
	const extraProp = "\r\n updateJson=old\r\n\tupdateJson \t=old\r\nupdateJson =old\r\nxupdateJson=keep\r\n# updateJson=keep  "
	const extraClean = "\nxupdateJson=keep\n# updateJson=keep  "
	template := moduleZIP(t, properties+extraProp, "更新\r\n")
	writeModule(t, a.app.cfg.ModulePath, template, time.Now())
	for _, path := range paths {
		w := a.call(t, "GET", path, "", 200, asHost(host))
		head := a.call(t, "HEAD", path, "", 200, asHost(host))
		if !reflect.DeepEqual(w.Header(), head.Header()) || head.Body.Len() != 0 ||
			head.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) ||
			w.Header().Get("Referrer-Policy") != "no-referrer" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("headers or HEAD body for %s", path)
		}
		switch path {
		case "/module/update.json":
			want := map[string]any{"version": "v0.2.3", "versionCode": float64(6),
				"zipUrl":    "https://Push.example:8443/module/update.zip?update_json=1",
				"changelog": "https://Push.example:8443/module/changelog.md"}
			if !reflect.DeepEqual(decode[map[string]any](t, w.Body.Bytes()), want) || w.Header().Get("Cache-Control") != "no-cache" {
				t.Fatal("incorrect manifest", w.Body.String())
			}
		case "/module/update.zip":
			if w.Header().Get("Content-Type") != "application/zip" || w.Header().Get("Content-Disposition") != `attachment; filename="xpush-v0.2.3.zip"` {
				t.Fatal("incorrect upgrade attachment headers")
			}
		case "/module/changelog.md":
			if w.Header().Get("Content-Type") != "text/markdown; charset=utf-8" || w.Body.String() != "更新\r\n" {
				t.Fatal("incorrect changelog")
			}
		}
		if got := a.call(t, "PUT", path, "", 405).Header().Get("Allow"); got != "GET, HEAD" {
			t.Fatal("incorrect Allow", got)
		}
		for _, host := range []string{"", "a/b", "a@b", "a b", "a?b", "host:", "host:65536", "host:abc", "[abc]", "2001:db8::1", "bad..host", "-bad"} {
			a.call(t, "GET", path, "", 400, asHost(host))
		}
	}
	for _, host := range []string{"localhost", "push.example.", "192.0.2.1:8443", "[2001:db8::1]", "[::1]:8443"} {
		a.call(t, "GET", paths[0], "", 200, asHost(host))
	}
	src := archiveFiles(t, template)
	for _, query := range []string{"", "?update_json=0", "?update_json=1"} {
		dst := archiveFiles(t, a.call(t, "GET", paths[1]+query, "", 200, asHost(host)).Body.Bytes())
		want := cleanProperties + extraClean
		if query == "?update_json=1" {
			want += "\nupdateJson=https://Push.example:8443/module/update.json\n"
		}
		if len(dst) != 3 || dst[0].Name != "module.prop" || entryText(t, dst[0]) != want ||
			dst[0].Mode() != src[0].Mode() || !dst[0].Modified.Equal(src[0].Modified) {
			t.Fatal("incorrect upgrade archive")
		}
		for i, f := range []*zip.File{src[1], src[3]} {
			copy := dst[i+1]
			if copy.Name != f.Name || copy.Mode() != f.Mode() || !copy.Modified.Equal(f.Modified) || copy.Method != f.Method || !bytes.Equal(rawEntry(t, copy), rawEntry(t, f)) {
				t.Fatal("changed template entry", f.Name)
			}
		}
	}
	a.signIn(t)
	for _, enabled := range []bool{true, false} {
		a.app.cfg.ModuleUpdate = enabled
		info := decode[map[string]json.RawMessage](t, a.call(t, "GET", "/admin/api/module", "", 200).Body.Bytes())
		if string(info["public_update"]) != strconv.FormatBool(enabled) {
			t.Fatal("incorrect public_update")
		}
	}
	for _, path := range paths {
		for _, method := range []string{"GET", "HEAD", "POST"} {
			w := a.call(t, method, path, "", 404)
			if method == "HEAD" && w.Body.Len() != 0 {
				t.Fatal("disabled HEAD returned a body")
			}
		}
	}
}

func TestModuleChangelogLimit(t *testing.T) {
	a := packageAdmin(t)
	prefix := strings.Repeat("x", (64<<10)-2)
	for i, tc := range []struct {
		notes []string
		want  string
	}{
		{nil, "XPush v0.2.3\n"},
		{[]string{""}, ""},
		{[]string{prefix + "ab界"}, prefix + "ab"},
		{[]string{prefix + "界"}, prefix},
	} {
		writeModule(t, a.app.cfg.ModulePath, moduleZIP(t, properties, tc.notes...), time.Unix(int64(i+1), 0))
		got := a.call(t, "GET", "/module/changelog.md", "", 200)
		if got.Body.String() != tc.want {
			t.Fatalf("changelog case %d: got %d bytes, want %d", i, got.Body.Len(), len(tc.want))
		}
	}
}

func TestModuleEntryNames(t *testing.T) {
	a := packageAdmin(t)
	for i, tc := range []struct {
		names  []string
		status int
	}{
		{[]string{"bin/", "bin/xpushd", "a..b"}, 200},
		{[]string{"/preset.toml"}, 404},
		{[]string{`bin\xpushd`}, 404},
		{[]string{"./preset.toml"}, 404},
		{[]string{"a//b"}, 404},
		{[]string{"bin//"}, 404},
		{[]string{"bin/../preset.toml"}, 404},
		{[]string{"../a"}, 404},
		{[]string{".."}, 404},
		{[]string{"module.prop"}, 404},
		{[]string{"changelog.md", "changelog.md"}, 404},
		{[]string{"other", "other/"}, 404},
		{[]string{"bin/", "bin/"}, 404},
	} {
		t.Run(strings.Join(tc.names, ","), func(t *testing.T) {
			entries := []zipEntry{{"module.prop", properties}}
			for _, name := range tc.names {
				entries = append(entries, zipEntry{name, ""})
			}
			writeModule(t, a.app.cfg.ModulePath, templateZIP(t, entries...), time.Unix(int64(i+1), 0))
			a.call(t, "GET", "/module/update.json", "", tc.status)
		})
	}
}

func TestModuleVersionCodeRange(t *testing.T) {
	a := packageAdmin(t)
	for i, tc := range []struct {
		code   string
		status int
	}{
		{"-1", 404}, {"0", 404}, {"1", 200}, {"2147483647", 200}, {"2147483648", 404},
	} {
		t.Run(tc.code, func(t *testing.T) {
			prop := strings.Replace(properties, "versionCode=6", "versionCode="+tc.code, 1)
			writeModule(t, a.app.cfg.ModulePath, moduleZIP(t, prop), time.Unix(int64(i+1), 0))
			w := a.call(t, "GET", "/module/update.json", "", tc.status)
			if tc.status == 200 {
				fields := decode[map[string]json.RawMessage](t, w.Body.Bytes())
				if string(fields["versionCode"]) != tc.code {
					t.Fatalf("versionCode = %s, want %s", fields["versionCode"], tc.code)
				}
			}
		})
	}
}

type zipResponseRecorder struct {
	*httptest.ResponseRecorder
	writes, largestWrite int
}

func (w *zipResponseRecorder) Write(p []byte) (int, error) {
	w.writes++
	w.largestWrite = max(w.largestWrite, len(p))
	return w.ResponseRecorder.Write(p)
}

func TestModuleZIPStreaming(t *testing.T) {
	a := packageAdmin(t)
	payload := make([]byte, 1<<20)
	rand.Read(payload)
	data := templateZIP(t, zipEntry{"module.prop", properties}, zipEntry{"bin/xpushd", string(payload)})
	writeModule(t, a.app.cfg.ModulePath, data, time.Now())
	for _, tc := range []struct{ host, query, updateLine string }{
		{"push.example", "?update_json=1", "updateJson=https://push.example/module/update.json\n"},
		{"[::1]:8443", "?update_json=1", "updateJson=https://[::1]:8443/module/update.json\n"},
		{"push.example", "", ""},
		{"[::1]:8443", "?update_json=0", ""},
	} {
		target := "https://" + tc.host + "/module/update.zip" + tc.query
		get := &zipResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
		a.app.ServeHTTP(get, httptest.NewRequest("GET", target, nil))
		head := &zipResponseRecorder{ResponseRecorder: httptest.NewRecorder()}
		a.app.ServeHTTP(head, httptest.NewRequest("HEAD", target, nil))
		size := int64(get.Body.Len())
		if get.Code != 200 || head.Code != 200 || head.writes != 0 ||
			head.Result().ContentLength != size || get.Result().ContentLength != size {
			t.Fatal("incorrect streaming GET/HEAD response", target)
		}
		if get.writes < 2 || get.largestWrite >= len(payload) {
			t.Fatalf("expected incremental ZIP writes, got %d writes, largest %d bytes", get.writes, get.largestWrite)
		}
		files := archiveFiles(t, get.Body.Bytes())
		if len(files) != 2 || files[0].Name != "module.prop" || entryText(t, files[0]) != cleanProperties+tc.updateLine ||
			files[1].Name != "bin/xpushd" || entryText(t, files[1]) != string(payload) {
			t.Fatal("incorrect streamed ZIP", target)
		}
	}
}
