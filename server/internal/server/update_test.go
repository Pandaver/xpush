package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

const updatePath = "/admin/api/update"

func TestAdminUpdate(t *testing.T) {
	var calls atomic.Int32
	newVersion := "1" + Version
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.URL.RequestURI() != "/repos/Pandaver/xpush/releases?per_page=30" ||
			r.Header.Get("User-Agent") != "xpush-server/"+Version ||
			r.Header.Get("Accept") != "application/vnd.github+json" || r.Header.Get("X-GitHub-Api-Version") != "2022-11-28" {
			t.Error("unexpected GitHub request")
		}
		fmt.Fprintf(w, `[{"tag_name":"v%s"}]`, newVersion)
	}))
	defer upstream.Close()
	a := newAdmin(t)
	u := &a.app.updates
	if u.url != githubReleasesURL || u.client.Timeout != 10*time.Second {
		t.Fatal("unexpected GitHub client configuration")
	}
	u.url = strings.Replace(u.url, "https://api.github.com", upstream.URL, 1)
	a.app.cfg.UpdateCheck = true
	a.call(t, "GET", updatePath, "", 401)
	a.signIn(t)
	a.call(t, "GET", updatePath, "", 403, func(r *http.Request) { r.Header.Set("Origin", "https://other.example") })
	for _, method := range []string{"HEAD", "POST", "PUT", "PATCH", "DELETE"} {
		if w := a.call(t, method, updatePath, "", 405); w.Header().Get("Allow") != "GET" {
			t.Fatal("missing Allow header")
		}
	}
	a.app.cfg.UpdateCheck = false
	for _, path := range []string{updatePath, updatePath + "?refresh=1"} {
		res := decode[map[string]any](t, a.call(t, "GET", path, "", 200).Body.Bytes())
		if !reflect.DeepEqual(res, map[string]any{"current": Version, "enabled": false}) {
			t.Fatal(res)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("GitHub contacted before an authorized, enabled check")
	}
	a.app.cfg.UpdateCheck = true
	first := decode[map[string]any](t, a.call(t, "GET", updatePath, "", 200).Body.Bytes())
	refreshed := decode[map[string]any](t, a.call(t, "GET", updatePath+"?refresh=1", "", 200).Body.Bytes())
	if _, ok := first["error"]; !ok || first["error"] != nil || first["enabled"] != true || first["current"] != Version ||
		first["latest"] != newVersion || first["newer"] != true || first["checked_at"] == nil ||
		!reflect.DeepEqual(first, refreshed) || calls.Load() != 1 {
		t.Fatal(first, refreshed, calls.Load())
	}
	u.lastAttempt = time.Now().Add(-time.Minute)
	a.call(t, "GET", updatePath+"?refresh=1", "", 200)
	if calls.Load() != 2 {
		t.Fatal("refresh did not recheck")
	}
}

func TestUpdateReleaseSelection(t *testing.T) {
	notes := strings.Repeat("a", maxReleaseNotes-1)
	at := time.Date(2026, 12, 6, 0, 10, 0, 123000000, time.UTC)
	items := []map[string]any{
		{"tag_name": "v100.0.0", "draft": true}, {"tag_name": "v101.0.0", "prerelease": true},
		{"tag_name": "102.0.0"}, {"tag_name": "v103.0.0-rc.1"}, {"tag_name": "v104.0"}, {"tag_name": "v105.0.0+build"},
		{"tag_name": "v10.0.0", "html_url": "https://github.com.evil.example/Pandaver/xpush/releases/tag/v10.0.0", "published_at": at, "body": notes + "新"},
		{"tag_name": "v2.0.0", "html_url": releasePagePrefix + "custom"},
		{"tag_name": "v0.0.1"},
	}
	for i := 1; i <= 12; i++ {
		items = append(items, map[string]any{"tag_name": fmt.Sprintf("v1.0.%d", i)})
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(items)
	}))
	defer upstream.Close()
	u := updateChecker{url: upstream.URL, client: upstream.Client()}
	got := u.check(false)
	if got.Error != nil || got.Latest == nil || *got.Latest != "10.0.0" || !got.Newer || len(got.Releases) != 10 {
		t.Fatal("unexpected release selection")
	}
	first := got.Releases[0]
	if first.Version != "10.0.0" || first.URL != releasePagePrefix+"tag/v10.0.0" || first.PublishedAt != at.UnixMilli() ||
		first.Notes != notes || !utf8.ValidString(first.Notes) || got.Releases[1].URL != releasePagePrefix+"custom" {
		t.Fatal("incorrect release metadata")
	}
	for i, rel := range got.Releases[2:] {
		if rel.Version != fmt.Sprintf("1.0.%d", 12-i) {
			t.Fatal("unexpected version order", rel.Version)
		}
	}
}

func TestUpdateNoNewRelease(t *testing.T) {
	for _, tc := range []struct{ name, body, latest string }{
		{"current", fmt.Sprintf(`[{"tag_name":"v%s"}]`, Version), Version},
		{"older", `[{"tag_name":"v0.0.1"}]`, "0.0.1"},
		{"empty", "[]", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, tc.body) }))
			defer upstream.Close()
			u := updateChecker{url: upstream.URL, client: upstream.Client()}
			got := u.check(false)
			if got.Error != nil || got.Newer || got.Releases == nil || len(got.Releases) != 0 ||
				(got.Latest == nil) != (tc.latest == "") || (got.Latest != nil && *got.Latest != tc.latest) {
				t.Fatal(got)
			}
		})
	}
}

func TestUpdateFailureKeepsLastSuccess(t *testing.T) {
	for _, tc := range []struct{ name, reason string }{
		{"status", "network"}, {"ratelimit", "rate_limited"}, {"toomany", "rate_limited"}, {"timeout", "network"}, {"oversize", "bad_response"}, {"invalid", "bad_response"}, {"null", "bad_response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var succeed atomic.Bool
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if succeed.Load() {
					io.WriteString(w, `[{"tag_name":"v10.0.0","body":"retained notes"}]`)
					return
				}
				switch tc.name {
				case "status":
					w.WriteHeader(http.StatusForbidden)
				case "ratelimit":
					w.Header().Set("X-RateLimit-Remaining", "0")
					w.WriteHeader(http.StatusForbidden)
				case "toomany":
					w.WriteHeader(http.StatusTooManyRequests)
				case "timeout":
					w.(http.Flusher).Flush()
					<-r.Context().Done()
				case "oversize":
					io.WriteString(w, "[]"+strings.Repeat(" ", maxReleaseBody-1))
				case "invalid":
					io.WriteString(w, "[]{}")
				case "null":
					io.WriteString(w, "null")
				}
			}))
			defer upstream.Close()
			u := updateChecker{url: upstream.URL, client: upstream.Client()}
			if tc.name == "timeout" {
				u.client.Timeout = 250 * time.Millisecond
			}
			first := u.check(false)
			if first.Error == nil || *first.Error != tc.reason || first.CheckedAt == nil || first.Latest != nil ||
				first.Newer || first.Releases == nil || len(first.Releases) != 0 {
				t.Fatal("wrong initial failure", first)
			}
			succeed.Store(true)
			u.lastAttempt = time.Now().Add(-10 * time.Minute)
			ok := u.check(false)
			if ok.Error != nil || !ok.Newer || ok.Latest == nil || *ok.Latest != "10.0.0" || len(ok.Releases) != 1 {
				t.Fatal("failed to recover", ok)
			}
			succeed.Store(false)
			u.lastAttempt = time.Now().Add(-time.Minute)
			got := u.check(true)
			if got.Error == nil || *got.Error != tc.reason || got.CheckedAt == nil || *got.CheckedAt < *ok.CheckedAt ||
				!got.Newer || got.Latest != ok.Latest || !reflect.DeepEqual(got.Releases, ok.Releases) {
				t.Fatal("did not keep last successful check", got)
			}
		})
	}
}

func TestUpdateCacheIntervals(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) >= 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		io.WriteString(w, "[]")
	}))
	defer upstream.Close()
	u := updateChecker{url: upstream.URL, client: upstream.Client()}
	u.check(false)
	for _, tc := range []struct {
		age     time.Duration
		refresh bool
		calls   int32
	}{
		{5*time.Hour + 59*time.Minute, false, 1}, {59 * time.Second, true, 1},
		{6 * time.Hour, false, 2}, {time.Minute, true, 3},
		{9*time.Minute + 59*time.Second, false, 3}, {59 * time.Second, true, 3},
		{10 * time.Minute, false, 4}, {time.Minute, true, 5},
	} {
		u.lastAttempt = time.Now().Add(-tc.age)
		u.check(tc.refresh)
		if got := calls.Load(); got != tc.calls {
			t.Fatalf("after %s (refresh=%t): %d calls, want %d", tc.age, tc.refresh, got, tc.calls)
		}
	}
}

func TestConcurrentUpdateSurvivesCallerCancellation(t *testing.T) {
	started := make(chan struct{})
	finish := make(chan struct{})
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-finish:
			io.WriteString(w, "[]")
		case <-r.Context().Done():
			t.Error("caller canceled shared GitHub request")
		}
	}))
	defer upstream.Close()
	a := newAdmin(t)
	a.signIn(t)
	a.app.cfg.UpdateCheck = true
	a.app.updates.url = upstream.URL
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	results := make(chan *httptest.ResponseRecorder, 8)
	run := func(ctx context.Context) {
		r := httptest.NewRequestWithContext(ctx, "GET", updatePath+"?refresh=1", nil)
		r.AddCookie(a.cookie)
		w := httptest.NewRecorder()
		a.app.ServeHTTP(w, r)
		results <- w
	}
	go run(ctx)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		close(finish)
		t.Fatal("first query did not start")
	}
	for i := 1; i < cap(results); i++ {
		go run(t.Context())
	}
	cancel()
	close(finish)
	var first string
	for i := 0; i < cap(results); i++ {
		w := <-results
		got := decode[updateResult](t, w.Body.Bytes())
		if w.Code != 200 || got.Error != nil || got.CheckedAt == nil || (i > 0 && w.Body.String() != first) {
			t.Fatal(w.Code, w.Body.String())
		}
		first = w.Body.String()
	}
	if calls.Load() != 1 {
		t.Fatal("concurrent queries reached GitHub", calls.Load())
	}
}
