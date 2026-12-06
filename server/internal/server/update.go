package server

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	githubReleasesURL = "https://api.github.com/repos/Pandaver/xpush/releases?per_page=30"
	releasePagePrefix = "https://github.com/Pandaver/xpush/releases/"
	maxReleaseBody    = 2 << 20
	maxReleaseNotes   = 16 << 10
)

var releaseTag = regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)

type release struct {
	Version     string `json:"version"`
	URL         string `json:"url"`
	PublishedAt int64  `json:"published_at"`
	Notes       string `json:"notes"`
}

type updateResult struct {
	Latest    *string   `json:"latest"`
	Newer     bool      `json:"newer"`
	Releases  []release `json:"releases"`
	CheckedAt *int64    `json:"checked_at"`
	Error     *string   `json:"error"`
}

type updateChecker struct {
	url    string
	client *http.Client

	mu          sync.Mutex
	lastAttempt time.Time
	result      updateResult
}

func (s *Server) adminUpdate(w http.ResponseWriter, r *http.Request) {
	response := struct {
		Enabled bool   `json:"enabled"`
		Current string `json:"current"`
		*updateResult
	}{Enabled: s.cfg.UpdateCheck, Current: Version}
	if response.Enabled {
		result := s.updates.check(r.URL.Query().Get("refresh") == "1")
		response.updateResult = &result
	}
	reply(w, http.StatusOK, response)
}

func (u *updateChecker) check(refresh bool) updateResult {
	// Only update requests take this lock. Waiters reuse the completed query.
	u.mu.Lock()
	defer u.mu.Unlock()
	ttl := 6 * time.Hour
	if refresh {
		ttl = time.Minute
	} else if u.result.Error != nil {
		ttl = 10 * time.Minute
	}
	now := time.Now()
	if !u.lastAttempt.IsZero() && now.Sub(u.lastAttempt) < ttl {
		return u.result
	}
	u.lastAttempt = now
	releases, reason := u.fetch()
	if reason == "" {
		u.result = updateResult{Releases: []release{}}
		if len(releases) > 0 {
			latest := releases[0].Version
			u.result.Latest = &latest
		}
		for _, rel := range releases {
			if len(u.result.Releases) == 10 || compareVersions(rel.Version, Version) <= 0 {
				break
			}
			u.result.Releases = append(u.result.Releases, rel)
		}
		u.result.Newer = len(u.result.Releases) != 0
	} else {
		u.result.Error = &reason
		if u.result.Releases == nil {
			u.result.Releases = []release{}
		}
	}
	checked := now.UnixMilli()
	u.result.CheckedAt = &checked
	return u.result
}

func (u *updateChecker) fetch() ([]release, string) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, u.url, nil)
	if err != nil {
		return nil, "network"
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "xpush-server/"+Version)
	resp, err := u.client.Do(req)
	if err != nil {
		return nil, "network"
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Anonymous API calls are limited per IP (60 an hour), which a server behind a shared
		// address can run out of. Report it so the page does not claim GitHub is unreachable.
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusForbidden &&
			(resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "") {
			return nil, "rate_limited"
		}
		return nil, "network"
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReleaseBody+1))
	if err != nil {
		return nil, "network"
	}
	if len(body) > maxReleaseBody || !utf8.Valid(body) {
		return nil, "bad_response"
	}
	var items []struct {
		Tag        string `json:"tag_name"`
		URL        string `json:"html_url"`
		Body       string
		Draft      bool
		Prerelease bool
		Published  string `json:"published_at"`
	}
	if json.Unmarshal(body, &items) != nil || items == nil {
		return nil, "bad_response"
	}
	var releases []release
	for _, item := range items {
		if item.Draft || item.Prerelease || !releaseTag.MatchString(item.Tag) {
			continue
		}
		rel := release{Version: item.Tag[1:], Notes: item.Body, URL: item.URL}
		if item.Published != "" {
			at, err := time.Parse(time.RFC3339, item.Published)
			if err != nil {
				return nil, "bad_response"
			}
			rel.PublishedAt = at.UnixMilli()
		}
		if !strings.HasPrefix(rel.URL, releasePagePrefix) {
			rel.URL = releasePagePrefix + "tag/" + item.Tag
		}
		if len(rel.Notes) > maxReleaseNotes {
			end := maxReleaseNotes
			for !utf8.RuneStart(rel.Notes[end]) {
				end--
			}
			rel.Notes = rel.Notes[:end]
		}
		releases = append(releases, rel)
	}
	slices.SortFunc(releases, func(a, b release) int { return compareVersions(b.Version, a.Version) })
	return releases, ""
}

// Compare decimal components by length and then digits to avoid integer overflow.
func compareVersions(a, b string) int {
	for a != "" && b != "" {
		var x, y string
		x, a, _ = strings.Cut(a, ".")
		y, b, _ = strings.Cut(b, ".")
		x, y = strings.TrimLeft(x, "0"), strings.TrimLeft(y, "0")
		if n := cmp.Compare(len(x), len(y)); n != 0 {
			return n
		}
		if n := strings.Compare(x, y); n != 0 {
			return n
		}
	}
	return 0
}
