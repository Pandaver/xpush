package server

import (
	"archive/zip"
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"xpush/server/internal/config"
	"xpush/server/internal/tlsidentity"
)

const properties = "id=xpush\r\nupdateJson=obsolete\r\nversion=v0.2.3\r\nversionCode=6\r\n"
const cleanProperties = "id=xpush\nversion=v0.2.3\nversionCode=6\n"

type zipEntry struct{ name, data string }

func moduleZIP(t *testing.T, prop string, notes ...string) []byte {
	t.Helper()
	entries := []zipEntry{
		{"module.prop", prop}, {"bin/xpushd", "\x00\xffbinary"}, {"preset.toml", "obsolete"},
	}
	if len(notes) != 0 {
		entries = append(entries, zipEntry{"changelog.md", notes[0]})
	}
	return templateZIP(t, entries...)
}

func templateZIP(t *testing.T, entries ...zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, entry := range entries {
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate, Modified: time.Unix(1700000001, 0)}
		header.SetMode(0755)
		dst, err := w.CreateHeader(header)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(dst, entry.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func writeModule(t *testing.T, path string, data []byte, at time.Time) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func packageAdmin(t *testing.T) *adminClient {
	t.Helper()
	a := newAdmin(t)
	path := filepath.Join(t.TempDir(), "custom.toml")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.ModulePath != filepath.Join(filepath.Dir(path), "module.zip") {
		t.Fatal("module must be next to the selected config", err)
	}
	a.app.cfg.ModulePath = cfg.ModulePath
	a.app.cfg.ModuleUpdate = cfg.ModuleUpdate
	a.app.cfg.Mode = "proxy"
	return a
}

func issueForTest(t *testing.T, a *adminClient, path, body, origin string) (string, *packageOffer) {
	t.Helper()
	status := 200
	if path == "/admin/api/devices" {
		status = 201
	}
	before := time.Now()
	w := a.call(t, "POST", path, body, status, func(r *http.Request) {
		r.Host = "push.example:8443"
		if origin != "" {
			r.Header.Set("Origin", origin+"://"+r.Host)
		}
	})
	result := decode[struct {
		Item      json.RawMessage
		Token     string
		ServerPin json.RawMessage `json:"server_pin"`
		Package   json.RawMessage
	}](t, w.Body.Bytes())
	if len(result.Item) == 0 || len(result.Token) != 64 || len(result.Package) == 0 {
		t.Fatal("incomplete device response")
	}
	if len(result.ServerPin) == 0 {
		t.Fatal("missing server_pin")
	}
	pin := decode[*string](t, result.ServerPin)
	if pin != nil {
		t.Fatal("unexpected device pin for unreachable domain")
	}
	p := decode[*packageOffer](t, result.Package)
	if p != nil {
		key, ok := strings.CutPrefix(p.URL, "/pkg/")
		raw, err := base64.RawURLEncoding.Strict().DecodeString(key)
		if !ok || err != nil || len(raw) != 32 || p.Version == "" || p.ExpiresAt < before.Add(30*time.Minute).UnixMilli() ||
			p.ExpiresAt > time.Now().Add(30*time.Minute).UnixMilli() {
			t.Fatal("invalid package offer")
		}
	}
	return result.Token, p
}

func download(t *testing.T, app *Server, method, url string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, url, nil)
	r.Header.Set("X-Real-IP", "::ffff:192.0.2.10")
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" ||
		w.Header().Get("X-Content-Type-Options") != "nosniff" || (method == "HEAD" && w.Body.Len() != 0) {
		t.Fatalf("invalid %s download response, got %d, want %d", method, w.Code, status)
	}
	if status == 404 || status == 503 {
		message := invalidLink
		if status == 503 {
			message = "服务器上没有可用的模块模板。"
		}
		if w.Header().Get("Content-Type") != "text/plain; charset=utf-8" || (method == "GET" && w.Body.String() != message) {
			t.Fatal("incorrect download error")
		}
	}
	return w
}

func TestModuleAvailability(t *testing.T) {
	a := packageAdmin(t)
	path := a.app.cfg.ModulePath
	a.call(t, "GET", "/admin/api/module", "", 401)
	a.signIn(t)
	at := time.Now().Truncate(time.Second)
	for i, data := range [][]byte{nil, []byte("corrupt zip"), moduleZIP(t, "id=other\nversion=v1\nversionCode=1"),
		moduleZIP(t, "id=xpush\nversion=missing-code"), {}} {
		if data != nil {
			writeModule(t, path, data, at.Add(time.Duration(i)*time.Second))
			if len(data) == 0 {
				if err := os.Truncate(path, maxModuleBytes+1); err != nil {
					t.Fatal(err)
				}
			}
		}
		errorCode(t, a.call(t, "GET", "/admin/api/module", "", 404).Body.Bytes(), "no_module")
		_, pkg := issueForTest(t, a, "/admin/api/devices", fmt.Sprintf(`{"id":"phone%d"}`, i), "")
		if pkg != nil || strings.Count(a.logs.String(), `"msg":"module_template_invalid"`) != i {
			t.Fatal("invalid revision should be cached and logged once; missing file should be silent")
		}
	}
	for i, version := range []string{"v0.2.3", "v0.2.4"} {
		data := moduleZIP(t, strings.Replace(properties, "v0.2.3", version, 1))
		updated := at.Add(time.Duration(10+i) * time.Second)
		writeModule(t, path, data, updated)
		info := decode[moduleInfo](t, a.call(t, "GET", "/admin/api/module", "", 200).Body.Bytes())
		if info != (moduleInfo{Source: "data", Version: version, VersionCode: 6, Bytes: int64(len(data)), UpdatedAt: updated.UnixMilli()}) {
			t.Fatal("incorrect template metadata", info)
		}
		_, p := issueForTest(t, a, "/admin/api/devices/one/reset", "", "")
		if p == nil || p.Version != version {
			t.Fatal("stale offer after template replacement")
		}
	}
}

func archiveFiles(t *testing.T, data []byte) []*zip.File {
	t.Helper()
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return r.File
}

func rawEntry(t *testing.T, f *zip.File) []byte {
	t.Helper()
	r, err := f.OpenRaw()
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func checkPackage(t *testing.T, w *httptest.ResponseRecorder, template []byte, filename, addr, secret, pin, updateURL string) {
	t.Helper()
	if w.Header().Get("Content-Disposition") != `attachment; filename="xpush-`+filename+`.zip"` ||
		w.Header().Get("Content-Type") != "application/zip" || w.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) {
		t.Fatal("incorrect attachment headers")
	}
	src, dst := archiveFiles(t, template), archiveFiles(t, w.Body.Bytes())
	if len(dst) != len(src) {
		t.Fatal("unexpected ZIP entry count", len(dst))
	}
	for i, f := range dst {
		if f.Name != src[i].Name {
			t.Fatal("missing ZIP entry")
		}
		if f.Name == "module.prop" {
			want := cleanProperties
			if updateURL != "" {
				want += "updateJson=" + updateURL + "\n"
			}
			if entryText(t, f) != want || f.Mode() != src[i].Mode() || !f.Modified.Equal(src[i].Modified) {
				t.Fatal("incorrect module.prop or metadata")
			}
			continue
		}
		if f.Name != "preset.toml" {
			if !bytes.Equal(rawEntry(t, f), rawEntry(t, src[i])) || f.Mode() != src[i].Mode() || f.Method != src[i].Method {
				t.Fatal("template entry modified", f.Name)
			}
			continue
		}
		if f.Method != zip.Deflate || f.Mode().Perm() != 0600 || time.Since(f.Modified).Abs() > 5*time.Second {
			t.Fatal("incorrect preset metadata")
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		want := fmt.Sprintf("server = %q\ntoken = %q\n", addr, secret)
		if pin != "" {
			want += fmt.Sprintf("server_pin = %q\n", pin)
		}
		if err != nil || string(data) != want {
			t.Fatal("incorrect preset contents")
		}
	}
}

func TestPackageDeviceLifecycle(t *testing.T) {
	a := packageAdmin(t)
	a.signIn(t)
	data := moduleZIP(t, properties)
	writeModule(t, a.app.cfg.ModulePath, data, time.Now())
	var secrets []string
	var previous *packageOffer
	for i, origin := range []string{"https", "", "https"} {
		path, body := "/admin/api/devices/phone/reset", ""
		if i == 0 {
			path, body = "/admin/api/devices", `{"id":"phone"}`
		}
		token, p := issueForTest(t, a, path, body, origin)
		if p == nil {
			t.Fatal("missing package offer")
		}
		if previous != nil {
			download(t, a.app, "GET", previous.URL, 404)
		}
		addr := "wss://push.example:8443/ws"
		checkPackage(t, download(t, a.app, "GET", p.URL, 200), data, "phone", addr, token, "", "https://push.example:8443/module/update.json")
		secrets = append(secrets, token, strings.TrimPrefix(p.URL, "/pkg/"))
		previous = p
	}
	for _, path := range []string{"/pkg", "/pkg/", "/pkg/" + strings.Repeat("A", 43), previous.URL + "/", previous.URL + "=",
		previous.URL[:len(previous.URL)-1], "/pkg/%41" + previous.URL[6:], "/pkg/" + strings.Repeat("+", 43)} {
		download(t, a.app, "GET", path, 404)
	}
	restarted, err := New(a.app.db, a.app.cfg, a.app.log)
	if err != nil {
		t.Fatal(err)
	}
	download(t, restarted, "GET", previous.URL, 404)
	a.call(t, "POST", "/admin/api/devices/phone/revoke", "", 200)
	download(t, a.app, "GET", previous.URL, 404)
	logs := a.logs.String()
	if strings.Count(logs, `"msg":"package_link_created"`) != 3 || strings.Count(logs, `"msg":"package_downloaded","device":"phone","ip":"192.0.2.10"`) != 3 {
		t.Fatal("missing package audit events")
	}
	for _, value := range secrets {
		if strings.Contains(logs, value) {
			t.Fatal("secret in audit log")
		}
	}
}

type brokenTransfer struct{ *httptest.ResponseRecorder }

func (brokenTransfer) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestPackageRetriesAndExpiry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "module.zip")
	data := moduleZIP(t, properties)
	writeModule(t, path, data, time.Now())
	synctest.Test(t, func(t *testing.T) {
		s := &Server{cfg: config.Config{ModulePath: path}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		issue := func() string {
			return s.links.issue("old./设备", "wss://example/ws", token(), "v0.2.3", nil, nil, time.Now()).URL
		}
		p := issue()
		download(t, s, "POST", p, 405)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		for range 3 {
			download(t, s, "GET", p, 503)
		}
		writeModule(t, path, []byte("broken"), time.Now())
		download(t, s, "HEAD", p, 503)
		writeModule(t, path, data, time.Now())
		for range 4 {
			s.ServeHTTP(brokenTransfer{httptest.NewRecorder()}, httptest.NewRequest("GET", p, nil))
			download(t, s, "HEAD", p, 200)
		}
		time.Sleep(3 * time.Minute)
		head := download(t, s, "HEAD", p, 200)
		for range 3 {
			w := download(t, s, "GET", p, 200)
			if w.Header().Get("Content-Disposition") != `attachment; filename="xpush-old----.zip"` ||
				head.Header().Get("Content-Length") != strconv.Itoa(w.Body.Len()) {
				t.Fatal("unsafe filename or incorrect HEAD length")
			}
		}
		download(t, s, "GET", p, 404)
		download(t, s, "HEAD", p, 404)

		p = issue()
		download(t, s, "GET", p, 200)
		time.Sleep(2*time.Minute - time.Millisecond)
		download(t, s, "GET", p, 200)
		time.Sleep(time.Millisecond)
		download(t, s, "GET", p, 404)

		unused, late := issue(), issue()
		time.Sleep(30*time.Minute - time.Millisecond)
		download(t, s, "GET", late, 200)
		download(t, s, "HEAD", unused, 200)
		time.Sleep(time.Millisecond)
		download(t, s, "GET", unused, 404)
		download(t, s, "GET", late, 404)
	})
}

func TestConcurrentPackageDownloads(t *testing.T) {
	a := packageAdmin(t)
	a.signIn(t)
	writeModule(t, a.app.cfg.ModulePath, moduleZIP(t, properties), time.Now())
	_, p := issueForTest(t, a, "/admin/api/devices/one/reset", "", "")
	if p == nil {
		t.Fatal("missing offer")
	}
	var codes [16]int
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range codes {
		wg.Go(func() {
			w := httptest.NewRecorder()
			r := httptest.NewRequest("GET", p.URL, nil)
			<-start
			a.app.ServeHTTP(w, r)
			codes[i] = w.Code
		})
	}
	close(start)
	wg.Wait()
	successes := 0
	for _, code := range codes {
		switch code {
		case 200:
			successes++
		case 404:
		default:
			t.Fatal("unexpected status", code)
		}
	}
	if successes != 3 {
		t.Fatal("successful downloads", successes)
	}
}

func TestPackageCapacityAndCleanup(t *testing.T) {
	a := packageAdmin(t)
	now := time.Now()
	var keys []string
	for i := range 1001 {
		at := now.Add(time.Duration(i-1000) * time.Millisecond)
		p := a.app.links.issue(strconv.Itoa(i), "", token(), "test", nil, nil, at)
		keys = append(keys, config.Digest(strings.TrimPrefix(p.URL, "/pkg/")))
	}
	links := a.app.links.byHash
	if len(links) != 1000 || links[keys[0]] != nil || links[keys[1]] == nil {
		t.Fatal("oldest link was not evicted")
	}
	for _, hash := range keys[1:11] {
		links[hash].expires = now
	}
	a.app.Cleanup(t.Context())
	if len(links) != 990 || links[keys[1]] != nil || links[keys[11]] == nil {
		t.Fatal("hourly cleanup retained expired links or removed live links")
	}
}

func TestBuiltinAndDataTemplateSwitch(t *testing.T) {
	a := packageAdmin(t)
	a.signIn(t)
	path := a.app.cfg.ModulePath
	builtin := filepath.Join(t.TempDir(), "bundle.zip")
	a.app.cfg.BuiltinModulePath = builtin
	const endpoint = "/admin/api/module"
	a.call(t, "GET", endpoint, "", 404)
	data := moduleZIP(t, properties)
	writeModule(t, builtin, data, time.Now())
	check := func(source string) {
		t.Helper()
		got := decode[moduleInfo](t, a.call(t, "GET", endpoint, "", 200).Body.Bytes())
		if got.Source != source || got.Version != "v0.2.3" {
			t.Fatal(got)
		}
	}
	check("builtin")
	// Identical inode, size and modification time; only the selected path changes.
	if err := os.Link(builtin, path); err != nil {
		t.Fatal(err)
	}
	check("data")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeModule(t, path, []byte("damaged"), time.Now())
	errorCode(t, a.call(t, "GET", endpoint, "", 404).Body.Bytes(), "no_module")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	check("builtin")
	writeModule(t, builtin, []byte("damaged"), time.Now())
	a.call(t, "GET", endpoint, "", 404)
}

func TestServerInfoAndDevicePin(t *testing.T) {
	until := time.Now().Add(time.Hour)
	root := probeCert(t, nil, true, until)
	proxy := probeCert(t, &root, false, until)
	own := probeCert(t, nil, false, until)
	pin := tlsidentity.Pin(own.Leaf)
	fingerprint := tlsidentity.Fingerprint(own.Leaf)
	routes := map[string]*tls.Config{
		"push.example:443":  probeEndpoint(proxy, tls.VersionTLS13),
		"192.0.2.1:8443":    probeEndpoint(own, tls.VersionTLS13),
		"alias.example:443": probeEndpoint(proxy, tls.VersionTLS13),
		"push.example:8443": probeEndpoint(proxy, tls.VersionTLS12),
	}
	for _, mode := range []string{"direct", "proxy"} {
		t.Run(mode, func(t *testing.T) {
			a := packageAdmin(t)
			a.app.cfg.Mode = mode
			a.app.cfg.Pin, a.app.cfg.CertSHA256 = pin, fingerprint
			withProbeRoots(a.app, root)
			a.app.dialContext = probeRoutes(routes)
			a.call(t, "GET", "/admin/api/server", "", 401)
			a.signIn(t)
			data := moduleZIP(t, properties)
			writeModule(t, a.app.cfg.ModulePath, data, time.Now())
			for i, tc := range []struct {
				host, kind, failure string
			}{
				{"push.example", "ca", ""}, {"192.0.2.1:8443", "pinned", ""},
				{"alias.example", "", "unknown_certificate"}, {"push.example:8443", "", "tls13_required"},
			} {
				atHost := func(r *http.Request) {
					r.Host = tc.host
					r.Header.Set("Origin", "https://"+r.Host)
				}
				info := decode[struct {
					Version, Mode, Pin string
					Cert               string `json:"cert_sha256"`
					Access             json.RawMessage
				}](t, a.call(t, "GET", "/admin/api/server", "", 200, atHost).Body.Bytes())
				if info.Version != Version || info.Mode != mode || info.Pin != pin || info.Cert != fingerprint {
					t.Fatal("wrong server metadata")
				}
				checkAccess(t, info.Access, tc.kind, true, tc.failure)

				id := fmt.Sprintf("phone%d", i)
				var previousToken string
				for _, reset := range []bool{false, true} {
					a.app.cfg.ModuleUpdate = !reset
					path, body, status := "/admin/api/devices", fmt.Sprintf(`{"id":%q}`, id), 201
					if reset {
						path, body, status = path+"/"+id+"/reset", "", 200
					}
					device := decode[struct {
						Token           string
						ServerPin       json.RawMessage `json:"server_pin"`
						Access, Package json.RawMessage
					}](t, a.call(t, "POST", path, body, status, atHost).Body.Bytes())
					if len(device.Token) != 64 || previousToken == device.Token || a.app.auth.Devices[config.Digest(device.Token)] != id {
						t.Fatal("expected a fresh working device token")
					}
					previousToken = device.Token
					checkAccess(t, device.Access, tc.kind, true, tc.failure)
					serverPin := decode[*string](t, device.ServerPin)
					expectedPin := ""
					if tc.kind == "pinned" {
						expectedPin = pin
						if serverPin == nil || *serverPin != pin {
							t.Fatal("missing device pin")
						}
					} else if serverPin != nil {
						t.Fatal("unexpected device pin")
					}
					offer := decode[*packageOffer](t, device.Package)
					if tc.failure != "" {
						if offer != nil {
							t.Fatal("offered package for unusable address")
						}
						continue
					}
					if offer == nil {
						t.Fatal("missing package")
					}
					var wantUpdate *string
					var updateURL string
					if a.app.cfg.ModuleUpdate && tc.kind == "ca" {
						updateURL = "https://" + tc.host + "/module/update.json"
						wantUpdate = &updateURL
					}
					fields := decode[map[string]json.RawMessage](t, device.Package)
					wantJSON, _ := json.Marshal(wantUpdate)
					if !bytes.Equal(fields["update_json"], wantJSON) {
						t.Fatal("incorrect update_json in package offer", string(fields["update_json"]))
					}
					// A download uses the access settings captured at issuance.
					a.app.cfg.Pin = ""
					checkPackage(t, download(t, a.app, "GET", offer.URL, 200), data, id, "wss://"+tc.host+"/ws", device.Token, expectedPin, updateURL)
					a.app.cfg.Pin = pin
				}
			}
		})
	}
}
