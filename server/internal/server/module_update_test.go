package server

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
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
	const extraProp = "\r\n updateJson=keep\r\nupdateJson=remove\r\n# comment  "
	const extraClean = "\n updateJson=keep\n# comment  "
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

func TestModuleZIPCache(t *testing.T) {
	a := packageAdmin(t)
	path := a.app.cfg.ModulePath
	now := time.Now()
	writeModule(t, path, moduleZIP(t, properties), now)
	module := a.app.moduleTemplate()
	get := func(host string, withUpdateJSON bool) []byte {
		t.Helper()
		data, err := module.updateZIP(host, withUpdateJSON)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	first := get("one", true)
	if &first[0] != &get("one", true)[0] || bytes.Equal(first, get("one", false)) || bytes.Equal(first, get("two", true)) {
		t.Fatal("incorrect reuse of cached variants")
	}
	for i := range 10 {
		get(fmt.Sprintf("host%d", i), true)
		if len(module.updates) > 8 {
			t.Fatal("cache exceeded limit")
		}
	}
	if &first[0] == &get("one", true)[0] {
		t.Fatal("oldest variant retained")
	}
	writeModule(t, path, moduleZIP(t, properties+"comment=changed"), now.Add(time.Second))
	w := a.call(t, "GET", "/module/update.zip?update_json=1", "", 200, asHost("one"))
	if !strings.Contains(entryText(t, archiveFiles(t, w.Body.Bytes())[0]), "comment=changed\n") {
		t.Fatal("served stale archive after same-version template replacement")
	}
	if a.app.moduleTemplate() == module || len(a.app.moduleTemplate().updates) != 1 {
		t.Fatal("template replacement retained the old cache")
	}
}
