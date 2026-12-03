// SPDX-License-Identifier: AGPL-3.0-only

package board

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wielandtech-labs/sluice/pkg/forge"
)

type fakeForge struct {
	prs             []forge.PullRequest
	issues          []forge.Issue
	issuesTruncated bool
	err             error
}

func (f *fakeForge) OpenPullRequests(context.Context, string) ([]forge.PullRequest, bool, error) {
	return f.prs, false, f.err
}

func (f *fakeForge) OpenIssues(context.Context, string) ([]forge.Issue, bool, error) {
	return f.issues, f.issuesTruncated, f.err
}

func sample() *fakeForge {
	now := time.Now()
	return &fakeForge{
		prs: []forge.PullRequest{
			{Number: 1, Title: "broken", URL: "https://x/1", Checks: forge.ChecksFailing, FailingChecks: []string{"build", "test"}, UpdatedAt: now.Add(-3 * time.Hour)},
			{Number: 2, Title: "ready", URL: "https://x/2", Checks: forge.ChecksPassing, UpdatedAt: now.Add(-1 * time.Hour)},
			{Number: 3, Title: "running", URL: "https://x/3", Checks: forge.ChecksPending, UpdatedAt: now},
			{Number: 4, Title: "wip", URL: "https://x/4", Draft: true, Checks: forge.ChecksFailing, UpdatedAt: now},
			{Number: 7, Title: "unreadable", URL: "https://x/7", Checks: forge.ChecksUnknown, UpdatedAt: now},
			{Number: 8, Title: "approved", URL: "https://x/8", Checks: forge.ChecksPassing, Review: forge.ReviewApproved, UpdatedAt: now.Add(-4 * time.Hour)},
			{Number: 9, Title: "sent back", URL: "https://x/9", Checks: forge.ChecksPassing, Review: forge.ReviewChangesRequested, UpdatedAt: now},
			{Number: 10, Title: "no ci", URL: "https://x/10", Checks: forge.ChecksNone, UpdatedAt: now.Add(-5 * time.Hour)},
			{Number: 12, Title: "reviews unreadable", URL: "https://x/12", Checks: forge.ChecksPassing, Review: forge.ReviewUnknown, UpdatedAt: now},
			{Number: 11, Title: "sent back and red", URL: "https://x/11", Checks: forge.ChecksFailing, FailingChecks: []string{"lint"}, Review: forge.ReviewChangesRequested, UpdatedAt: now.Add(-6 * time.Hour)},
		},
		issues: []forge.Issue{
			{Number: 5, Title: "<script>alert(1)</script>", URL: "https://x/5", Labels: []string{"needs-human"}, UpdatedAt: now.Add(-2 * time.Hour)},
			{Number: 6, Title: "for an agent", URL: "javascript:alert(1)", Labels: []string{"agent-ready"}, UpdatedAt: now},
		},
	}
}

func TestInboxRules(t *testing.T) {
	b := New(sample(), []string{"o/r"}, "needs-human")
	b.Refresh(context.Background())

	got := b.Inbox()
	want := []struct {
		number int
		reason string
	}{
		{2, "ready for review"},
		{5, "labelled needs-human"},
		{1, "checks failing: build, test"},
		{8, "approved, ready to merge"},
		{10, "ready for review, no checks ran"},
		{11, "checks failing: lint"},
	}
	if len(got) != len(want) {
		t.Fatalf("inbox has %d items, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].Number != w.number || got[i].Reason != w.reason {
			t.Errorf("item %d = #%d %q, want #%d %q", i, got[i].Number, got[i].Reason, w.number, w.reason)
		}
	}
}

func TestRefreshErrorKeepsOldData(t *testing.T) {
	f := sample()
	b := New(f, []string{"o/r"}, "needs-human")
	b.Refresh(context.Background())

	f.err = errors.New("boom")
	b.Refresh(context.Background())

	p, _ := b.Project("o/r")
	if p.Err != "boom" || len(p.PRs) != 10 || p.FetchedAt.IsZero() {
		t.Errorf("project after failed refresh = err %q, %d PRs, fetched %v", p.Err, len(p.PRs), p.FetchedAt)
	}
}

func TestPages(t *testing.T) {
	b := New(sample(), []string{"o/r"}, "needs-human")
	b.Refresh(context.Background())
	h := b.Handler()

	get := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}

	for path, want := range map[string]string{
		"/":                 `href="/p/o/r"`,
		"/inbox":            "checks failing: build, test",
		"/p/o/r":            "for an agent",
		"/healthz":          "ok",
		"/static/style.css": "color-scheme",
	} {
		rec := get(http.MethodGet, path)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("GET %s = %d, body missing %q", path, rec.Code, want)
		}
	}

	page := get(http.MethodGet, "/p/o/r")
	if body := page.Body.String(); strings.Contains(body, "<script>alert") || strings.Contains(body, `href="javascript:`) {
		t.Error("forge text was not escaped")
	}
	for _, badge := range []string{`<span class="badge passing">approved</span>`, `<span class="badge pending">changes requested</span>`} {
		if !strings.Contains(page.Body.String(), badge) {
			t.Errorf("project page missing %s", badge)
		}
	}
	if page.Header().Get("Content-Security-Policy") == "" {
		t.Error("missing Content-Security-Policy")
	}

	if rec := get(http.MethodGet, "/p/o/unknown"); rec.Code != http.StatusNotFound {
		t.Errorf("unknown project = %d", rec.Code)
	}
	if rec := get(http.MethodPost, "/inbox"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST /inbox = %d, want 405", rec.Code)
	}
}

func TestTruncatedProject(t *testing.T) {
	f := sample()
	b := New(f, []string{"o/r"}, "needs-human")
	b.Refresh(context.Background())
	h := b.Handler()
	body := func(path string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Body.String()
	}
	if p, _ := b.Project("o/r"); p.Truncated || strings.Contains(body("/"), ">truncated<") {
		t.Error("complete project is marked truncated")
	}

	f.issuesTruncated = true
	b.Refresh(context.Background())
	if p, _ := b.Project("o/r"); !p.Truncated {
		t.Error("project not marked truncated")
	}
	for _, path := range []string{"/", "/p/o/r"} {
		if !strings.Contains(body(path), ">truncated<") {
			t.Errorf("GET %s does not show truncated", path)
		}
	}
}

func TestAgo(t *testing.T) {
	for d, want := range map[time.Duration]string{
		10 * time.Second: "just now",
		5 * time.Minute:  "5m ago",
		3 * time.Hour:    "3h ago",
		72 * time.Hour:   "3d ago",
	} {
		if got := ago(d); got != want {
			t.Errorf("ago(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestRateLimitedProject(t *testing.T) {
	f := sample()
	b := New(f, []string{"o/r"}, "needs-human")
	b.Refresh(context.Background())

	until := time.Date(2026, 12, 2, 15, 4, 0, 0, time.UTC)
	f.err = &forge.RateLimitError{Until: until}
	b.Refresh(context.Background())

	p, _ := b.Project("o/r")
	if !p.RateLimitedUntil.Equal(until) || len(p.PRs) != 10 || p.FetchedAt.IsZero() {
		t.Errorf("project = rate limited until %v, %d PRs, fetched %v", p.RateLimitedUntil, len(p.PRs), p.FetchedAt)
	}
	h := b.Handler()
	body := func(path string) string {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Body.String()
	}
	if got := body("/p/o/r"); !strings.Contains(got, "Rate limited by the forge until Dec 2 15:04 UTC, showing older data") {
		t.Errorf("project page does not say it is rate limited:\n%s", got)
	}
	if got := body("/"); !strings.Contains(got, ">rate limited<") {
		t.Error("index does not say the project is rate limited")
	}

	// The next successful refresh clears it.
	f.err = nil
	b.Refresh(context.Background())
	if p, _ := b.Project("o/r"); !p.RateLimitedUntil.IsZero() || p.Err != "" {
		t.Errorf("after recovery: until %v, err %q", p.RateLimitedUntil, p.Err)
	}
}

// limitingForge rate limits one repo once the slow repos are mid-request,
// and holds those requests until their context is cancelled.
type limitingForge struct {
	limited string
	until   time.Time
	slow    sync.WaitGroup // done once per slow repo that has started

	mu       sync.Mutex
	started  []string
	canceled []string
}

func (f *limitingForge) OpenPullRequests(ctx context.Context, repo string) ([]forge.PullRequest, bool, error) {
	f.mu.Lock()
	f.started = append(f.started, repo)
	f.mu.Unlock()
	if repo == f.limited {
		f.slow.Wait()
		return nil, false, &forge.RateLimitError{Until: f.until}
	}
	if strings.HasPrefix(repo, "o/slow") {
		f.slow.Done()
		select {
		case <-ctx.Done():
			f.mu.Lock()
			f.canceled = append(f.canceled, repo)
			f.mu.Unlock()
			return nil, false, ctx.Err()
		case <-time.After(5 * time.Second):
			return nil, false, nil
		}
	}
	return nil, false, nil
}

func (f *limitingForge) OpenIssues(context.Context, string) ([]forge.Issue, bool, error) {
	return nil, false, nil
}

func TestRateLimitStopsTheRestOfARefresh(t *testing.T) {
	if refreshWorkers < 4 {
		t.Fatal("this test needs the three slow repos and the limited one in flight at once")
	}
	until := time.Date(2026, 12, 2, 15, 4, 0, 0, time.UTC)
	repos := []string{"o/slow1", "o/slow2", "o/slow3", "o/limited", "o/later1", "o/later2"}
	f := &limitingForge{limited: "o/limited", until: until}
	f.slow.Add(3)
	b := New(f, repos, "needs-human")
	b.Refresh(context.Background())

	// Requests in flight are cancelled and repos not yet started never ask.
	slices.Sort(f.canceled)
	if want := []string{"o/slow1", "o/slow2", "o/slow3"}; !slices.Equal(f.canceled, want) {
		t.Errorf("cancelled = %q, want %q", f.canceled, want)
	}
	for _, r := range f.started {
		if strings.HasPrefix(r, "o/later") {
			t.Errorf("%s asked the forge after the limit", r)
		}
	}
	// Every repo that did not finish says it is rate limited, not cancelled.
	for _, r := range repos {
		if p, _ := b.Project(r); !p.RateLimitedUntil.Equal(until) {
			t.Errorf("%s: rate limited until %v, err %q", r, p.RateLimitedUntil, p.Err)
		}
	}
}

func TestShutdownLeavesProjectsAlone(t *testing.T) {
	f := sample()
	b := New(f, []string{"o/r"}, "needs-human")
	b.Refresh(context.Background())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.err = errors.New("must not be asked")
	b.Refresh(ctx)
	if p, _ := b.Project("o/r"); p.Err != "" || len(p.PRs) != 10 {
		t.Errorf("after shutdown: err %q, %d PRs", p.Err, len(p.PRs))
	}
}
