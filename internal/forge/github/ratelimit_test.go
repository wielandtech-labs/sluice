// SPDX-License-Identifier: AGPL-3.0-only

package github

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wielandtech-labs/sluice/pkg/forge"
)

// scripted serves one handler per request in order and counts requests.
type scripted struct {
	mu    sync.Mutex
	steps []http.HandlerFunc
	reqs  []*http.Request
}

func (s *scripted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	n := len(s.reqs)
	s.reqs = append(s.reqs, r)
	s.mu.Unlock()
	if n >= len(s.steps) {
		http.Error(w, "unexpected request", http.StatusTeapot)
		return
	}
	s.steps[n](w, r)
}

func (s *scripted) requests() []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*http.Request(nil), s.reqs...)
}

var t0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

func scriptedClient(t *testing.T, steps ...http.HandlerFunc) (*Client, *scripted, *time.Time) {
	t.Helper()
	s := &scripted{steps: steps}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	now := t0
	return &Client{BaseURL: srv.URL, HTTP: srv.Client(), now: func() time.Time { return now }}, s, &now
}

func issuesBody(w http.ResponseWriter, etag string) {
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Write([]byte(`[{"number":3,"title":"bug","user":{"login":"a"},"labels":[]}]`))
}

func TestConditionalRequestReusesCachedBody(t *testing.T) {
	c, s, _ := scriptedClient(t,
		func(w http.ResponseWriter, r *http.Request) { issuesBody(w, `"v1"`) },
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotModified) },
	)
	for i := range 2 {
		issues, _, err := c.OpenIssues(context.Background(), "o/r")
		if err != nil || len(issues) != 1 || issues[0].Number != 3 {
			t.Fatalf("read %d: issues=%+v err=%v", i, issues, err)
		}
	}
	reqs := s.requests()
	if len(reqs) != 2 {
		t.Fatalf("%d requests", len(reqs))
	}
	if got := reqs[0].Header.Get("If-None-Match"); got != "" {
		t.Errorf("first request sent If-None-Match %q", got)
	}
	if got := reqs[1].Header.Get("If-None-Match"); got != `"v1"` {
		t.Errorf("second request If-None-Match = %q", got)
	}
}

func TestChangedResponseReplacesCache(t *testing.T) {
	c, s, _ := scriptedClient(t,
		func(w http.ResponseWriter, r *http.Request) { issuesBody(w, `"v1"`) },
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", `"v2"`)
			w.Write([]byte(`[]`))
		},
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNotModified) },
	)
	for range 3 {
		if _, _, err := c.OpenIssues(context.Background(), "o/r"); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.requests()[2].Header.Get("If-None-Match"); got != `"v2"` {
		t.Errorf("third request If-None-Match = %q", got)
	}
}

func TestCacheEntriesExpire(t *testing.T) {
	c, s, now := scriptedClient(t,
		func(w http.ResponseWriter, r *http.Request) { issuesBody(w, `"v1"`) },
		func(w http.ResponseWriter, r *http.Request) { issuesBody(w, `"v1"`) },
	)
	if _, _, err := c.OpenIssues(context.Background(), "o/r"); err != nil {
		t.Fatal(err)
	}
	// An entry unused for longer than cacheTTL is dropped by a later write,
	// so the next read is unconditional.
	*now = now.Add(cacheTTL + cacheSweep + time.Minute)
	c.store("/other", `"x"`, []byte(`[]`), *now)
	if _, _, err := c.OpenIssues(context.Background(), "o/r"); err != nil {
		t.Fatal(err)
	}
	if got := s.requests()[1].Header.Get("If-None-Match"); got != "" {
		t.Errorf("expired entry still sent If-None-Match %q", got)
	}
}

func rateLimited(status int, headers map[string]string, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}
}

func TestRateLimitBacksOffUntilReset(t *testing.T) {
	reset := t0.Add(30 * time.Minute)
	cases := []struct {
		name string
		resp http.HandlerFunc
		want time.Time
	}{
		{"primary limit", rateLimited(http.StatusForbidden, map[string]string{
			"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": strconv.FormatInt(reset.Unix(), 10),
		}, `{"message":"API rate limit exceeded"}`), reset},
		{"retry-after on 429", rateLimited(http.StatusTooManyRequests, map[string]string{"Retry-After": "120"}, ``), t0.Add(2 * time.Minute)},
		{"retry-after on 403", rateLimited(http.StatusForbidden, map[string]string{"Retry-After": "90"},
			`{"message":"You have exceeded a secondary rate limit"}`), t0.Add(90 * time.Second)},
		{"retry-after zero", rateLimited(http.StatusTooManyRequests, map[string]string{"Retry-After": "0"}, ``), t0.Add(secondaryBackoff)},
		{"secondary limit without headers", rateLimited(http.StatusForbidden, nil,
			`{"message":"You have exceeded a secondary rate limit"}`), t0.Add(secondaryBackoff)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, s, now := scriptedClient(t, tc.resp,
				func(w http.ResponseWriter, r *http.Request) { issuesBody(w, "") })
			_, _, err := c.OpenIssues(context.Background(), "o/r")
			var rl *forge.RateLimitError
			if !errors.As(err, &rl) || !rl.Until.Equal(tc.want) {
				t.Fatalf("err = %v, want rate limit until %s", err, tc.want)
			}
			// Until the reset no request reaches the forge.
			*now = tc.want.Add(-time.Second)
			if _, _, err := c.OpenIssues(context.Background(), "o/r"); !errors.As(err, &rl) {
				t.Errorf("before reset: err = %v", err)
			}
			if n := len(s.requests()); n != 1 {
				t.Errorf("%d requests before reset", n)
			}
			// After it, reads resume.
			*now = tc.want
			if issues, _, err := c.OpenIssues(context.Background(), "o/r"); err != nil || len(issues) != 1 {
				t.Errorf("after reset: %v %v", issues, err)
			}
		})
	}
}

func TestPermissionDeniedIsNotRateLimit(t *testing.T) {
	c, _, _ := scriptedClient(t, rateLimited(http.StatusForbidden, map[string]string{"X-RateLimit-Remaining": "4000"},
		`{"message":"Resource not accessible by integration"}`))
	_, _, err := c.OpenIssues(context.Background(), "o/r")
	var rl *forge.RateLimitError
	if err == nil || errors.As(err, &rl) {
		t.Errorf("err = %v", err)
	}
}

func TestLastRemainingRequestBlocksUntilReset(t *testing.T) {
	reset := t0.Add(10 * time.Minute)
	c, s, _ := scriptedClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
		issuesBody(w, "")
	})
	if _, _, err := c.OpenIssues(context.Background(), "o/r"); err != nil {
		t.Fatal(err)
	}
	_, _, err := c.OpenIssues(context.Background(), "o/r")
	var rl *forge.RateLimitError
	if !errors.As(err, &rl) || !rl.Until.Equal(reset) {
		t.Errorf("err = %v", err)
	}
	if n := len(s.requests()); n != 1 {
		t.Errorf("%d requests", n)
	}
}

func TestRateLimitDuringChecksFailsTheRead(t *testing.T) {
	// A limit hit while reading one pull request's checks must fail the whole
	// read, so the board keeps its last good data instead of showing every
	// pull request as unknown.
	c, _, _ := scriptedClient(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`[{"number":1,"head":{"sha":"aaa"}}]`))
		},
		rateLimited(http.StatusTooManyRequests, map[string]string{"Retry-After": "60"}, ``),
	)
	_, _, err := c.OpenPullRequests(context.Background(), "o/r")
	var rl *forge.RateLimitError
	if !errors.As(err, &rl) {
		t.Errorf("err = %v", err)
	}
}

func TestUndecodableBodyIsNotCached(t *testing.T) {
	c, s, _ := scriptedClient(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("ETag", `"bad"`)
			w.Write([]byte(`<html>oops</html>`))
		},
		func(w http.ResponseWriter, r *http.Request) { issuesBody(w, `"v1"`) },
	)
	if _, _, err := c.OpenIssues(context.Background(), "o/r"); err == nil {
		t.Fatal("bad body decoded")
	}
	if _, _, err := c.OpenIssues(context.Background(), "o/r"); err != nil {
		t.Fatal(err)
	}
	if got := s.requests()[1].Header.Get("If-None-Match"); got != "" {
		t.Errorf("bad body was cached: If-None-Match %q", got)
	}
}

func TestClosedAndMovedPullRequestsLeaveTheCache(t *testing.T) {
	head, number := "aaa", "1"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"`+r.URL.Path+`"`)
		switch {
		case r.URL.Path == "/repos/o/r/pulls":
			w.Write([]byte(`[{"number":` + number + `,"head":{"sha":"` + head + `"}}]`))
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			w.Write([]byte(`{"check_runs":[]}`))
		case strings.HasSuffix(r.URL.Path, "/status"):
			w.Write([]byte(`{"statuses":[]}`))
		default:
			w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	// Another repository's commits are left alone.
	c.store("/repos/o/other/commits/zzz/status?per_page=100&page=1", `"z"`, []byte(`{}`), time.Now())

	read := func() {
		t.Helper()
		if _, _, err := c.OpenPullRequests(context.Background(), "o/r"); err != nil {
			t.Fatal(err)
		}
	}
	commits := func() []string {
		c.mu.Lock()
		defer c.mu.Unlock()
		var keys []string
		for k := range c.cache {
			if strings.Contains(k, "/commits/") || strings.Contains(k, "/reviews") {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		return keys
	}

	read()
	// Pull request 1 is pushed to and closed; pull request 2 is opened.
	head, number = "bbb", "2"
	read()
	want := []string{
		"/repos/o/other/commits/zzz/status?per_page=100&page=1",
		"/repos/o/r/commits/bbb/check-runs?per_page=100&page=1",
		"/repos/o/r/commits/bbb/status?per_page=100&page=1",
		"/repos/o/r/pulls/2/reviews?per_page=100&page=1",
	}
	if got := commits(); !slices.Equal(got, want) {
		t.Errorf("cached commit entries = %q, want %q", got, want)
	}
}

func TestCancelledReadIsAnError(t *testing.T) {
	// A read cancelled while reading checks must fail rather than report the
	// pull request's checks and reviews as unknown.
	ctx, cancel := context.WithCancel(context.Background())
	c, _, _ := scriptedClient(t,
		func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(`[{"number":1,"head":{"sha":"aaa"}}]`))
			cancel()
		},
	)
	if prs, _, err := c.OpenPullRequests(ctx, "o/r"); !errors.Is(err, context.Canceled) {
		t.Errorf("prs = %+v, err = %v", prs, err)
	}
}
