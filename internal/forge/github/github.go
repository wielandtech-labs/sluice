// SPDX-License-Identifier: AGPL-3.0-only

// Package github implements forge.Reader against the GitHub REST API.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wielandtech-labs/sluice/pkg/forge"
)

// Lists are read pageSize items at a time, up to maxPages pages.
const (
	pageSize = 100
	maxPages = 10
)

// Unchanged responses are cached by URL and re-read with If-None-Match, so a
// 304 costs no rate limit. Entries unused for cacheTTL are dropped, checked at
// most every cacheSweep.
const (
	cacheTTL   = 24 * time.Hour
	cacheSweep = time.Hour
)

// secondaryBackoff is how long to wait after a secondary rate limit that names
// no retry time; GitHub asks for at least a minute.
const secondaryBackoff = time.Minute

// Client reads from GitHub. Token may be empty for public repositories.
// It is safe for concurrent use.
type Client struct {
	BaseURL string // e.g. https://api.github.com, no trailing slash
	Token   string
	HTTP    *http.Client

	now func() time.Time // nil means time.Now

	mu           sync.Mutex
	cache        map[string]*cached
	swept        time.Time
	blockedUntil time.Time
}

type cached struct {
	etag string
	body []byte
	used time.Time
}

// New returns a client for github.com.
func New(token string) *Client {
	return &Client{
		BaseURL: "https://api.github.com",
		Token:   token,
		HTTP:    &http.Client{Timeout: 20 * time.Second},
	}
}

func (c *Client) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	now := c.clock()
	c.mu.Lock()
	until := c.blockedUntil
	entry := c.cache[path]
	c.mu.Unlock()
	if now.Before(until) {
		return &forge.RateLimitError{Until: until}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "sluice-board")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if entry != nil {
		req.Header.Set("If-None-Match", entry.etag)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusNotModified && entry != nil:
		c.exhausted(resp.Header, now)
		c.mu.Lock()
		entry.used = now
		c.mu.Unlock()
		return json.Unmarshal(entry.body, out)
	case resp.StatusCode == http.StatusOK:
		c.exhausted(resp.Header, now)
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(body, out); err != nil {
			return err
		}
		if etag := resp.Header.Get("ETag"); etag != "" {
			c.store(path, etag, body, now)
		}
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	if until, ok := rateLimitedUntil(resp, body, now); ok {
		c.block(until)
		return &forge.RateLimitError{Until: until}
	}
	return fmt.Errorf("GET %s: %s: %s", path, resp.Status, strings.TrimSpace(string(body)))
}

// store caches body under path and drops entries that have gone unused.
func (c *Client) store(path, etag string, body []byte, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache = map[string]*cached{}
	}
	c.cache[path] = &cached{etag: etag, body: body, used: now}
	if now.Sub(c.swept) < cacheSweep {
		return
	}
	c.swept = now
	for k, e := range c.cache {
		if now.Sub(e.used) > cacheTTL {
			delete(c.cache, k)
		}
	}
}

func (c *Client) block(until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if until.After(c.blockedUntil) {
		c.blockedUntil = until
	}
}

// exhausted blocks further requests until the reset when a successful
// response used the last request of the window.
func (c *Client) exhausted(h http.Header, now time.Time) {
	if h.Get("X-RateLimit-Remaining") != "0" {
		return
	}
	if reset, ok := unixHeader(h, "X-RateLimit-Reset"); ok && reset.After(now) {
		c.block(reset)
	}
}

// rateLimitedUntil reports whether resp is a primary or secondary rate limit
// response and when to try again. A 403 that is not about rate limits, such
// as a missing permission, is not one.
func rateLimitedUntil(resp *http.Response, body []byte, now time.Time) (time.Time, bool) {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return time.Time{}, false
	}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs > 0 {
			return now.Add(time.Duration(secs) * time.Second), true
		}
		if t, err := http.ParseTime(ra); err == nil && t.After(now) {
			return t, true
		}
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" {
		if reset, ok := unixHeader(resp.Header, "X-RateLimit-Reset"); ok && reset.After(now) {
			return reset, true
		}
		return now.Add(secondaryBackoff), true
	}
	if resp.StatusCode == http.StatusTooManyRequests || strings.Contains(strings.ToLower(string(body)), "rate limit") {
		return now.Add(secondaryBackoff), true
	}
	return time.Time{}, false
}

func unixHeader(h http.Header, name string) (time.Time, bool) {
	n, err := strconv.ParseInt(h.Get(name), 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(n, 0), true
}

// list reads every page of a JSON array endpoint. truncated is true when
// maxPages full pages were read, so more items may exist.
func list[T any](ctx context.Context, c *Client, path string) (items []T, truncated bool, err error) {
	return listOf(ctx, c, path, func(page *[]T) []T { return *page })
}

// listOf reads every page of an endpoint whose page type P holds its items
// somewhere other than the top level, such as {"check_runs": [...]}.
func listOf[P, T any](ctx context.Context, c *Client, path string, items func(*P) []T) ([]T, bool, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	var all []T
	for page := 1; page <= maxPages; page++ {
		var p P
		if err := c.get(ctx, fmt.Sprintf("%s%sper_page=%d&page=%d", path, sep, pageSize, page), &p); err != nil {
			return nil, false, err
		}
		got := items(&p)
		all = append(all, got...)
		if len(got) < pageSize {
			return all, false, nil
		}
	}
	return all, true, nil
}

type apiUser struct {
	Login string `json:"login"`
}

type apiPull struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	HTMLURL   string    `json:"html_url"`
	User      apiUser   `json:"user"`
	Draft     bool      `json:"draft"`
	UpdatedAt time.Time `json:"updated_at"`
	Head      struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

type apiCheckRuns struct {
	CheckRuns []apiCheckRun `json:"check_runs"`
}

type apiCheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

type apiReview struct {
	User              apiUser `json:"user"`
	State             string  `json:"state"`
	CommitID          string  `json:"commit_id"`
	AuthorAssociation string  `json:"author_association"`
}

type apiCombinedStatus struct {
	Statuses []apiStatus `json:"statuses"`
}

type apiStatus struct {
	Context string `json:"context"`
	State   string `json:"state"`
}

type apiIssue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	HTMLURL     string    `json:"html_url"`
	User        apiUser   `json:"user"`
	UpdatedAt   time.Time `json:"updated_at"`
	PullRequest *struct{} `json:"pull_request"`
	Labels      []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// OpenPullRequests lists open pull requests with the check state of each head.
func (c *Client) OpenPullRequests(ctx context.Context, repo string) ([]forge.PullRequest, bool, error) {
	pulls, truncated, err := list[apiPull](ctx, c, fmt.Sprintf("/repos/%s/pulls?state=open", repo))
	if err != nil {
		return nil, false, err
	}
	out := make([]forge.PullRequest, 0, len(pulls))
	heads := make(map[string]bool, len(pulls))
	numbers := make(map[string]bool, len(pulls))
	for _, p := range pulls {
		heads[p.Head.SHA] = true
		numbers[strconv.Itoa(p.Number)] = true
		state, failing, checksTruncated, err := c.checks(ctx, repo, p.Head.SHA)
		if err != nil {
			return nil, false, err
		}
		review, reviewsTruncated, err := c.review(ctx, repo, p.Number, p.Head.SHA)
		if err != nil {
			return nil, false, err
		}
		truncated = truncated || checksTruncated || reviewsTruncated
		out = append(out, forge.PullRequest{
			Number:        p.Number,
			Title:         p.Title,
			URL:           p.HTMLURL,
			Author:        p.User.Login,
			HeadSHA:       p.Head.SHA,
			Draft:         p.Draft,
			UpdatedAt:     p.UpdatedAt,
			Checks:        state,
			FailingChecks: failing,
			Review:        review,
		})
	}
	c.forgetClosed(repo, heads, numbers)
	return out, truncated, nil
}

// forgetClosed drops cached check runs and statuses of repo's commits that
// are no longer the head of an open pull request, and cached reviews of pull
// requests that are no longer open. Those URLs would never be read again
// after a push, merge or close.
func (c *Client) forgetClosed(repo string, heads, numbers map[string]bool) {
	commits, pulls := "/repos/"+repo+"/commits/", "/repos/"+repo+"/pulls/"
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.cache {
		if rest, ok := strings.CutPrefix(k, commits); ok {
			if sha, _, _ := strings.Cut(rest, "/"); !heads[sha] {
				delete(c.cache, k)
			}
		} else if rest, ok := strings.CutPrefix(k, pulls); ok {
			if n, _, _ := strings.Cut(rest, "/"); !numbers[n] {
				delete(c.cache, k)
			}
		}
	}
}

// review reads the reviews on one pull request. If they cannot be read the
// state is unknown; only a fatal error is returned.
func (c *Client) review(ctx context.Context, repo string, number int, headSHA string) (forge.ReviewState, bool, error) {
	reviews, truncated, err := list[apiReview](ctx, c, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, number))
	if err != nil {
		if fatal(err) {
			return "", false, err
		}
		slog.Warn("reading reviews failed", "repo", repo, "pr", number, "err", err)
		return forge.ReviewUnknown, false, nil
	}
	return summariseReviews(reviews, headSHA), truncated, nil
}

func rateLimit(err error) bool {
	_, ok := errors.AsType[*forge.RateLimitError](err)
	return ok
}

// fatal reports whether err from reading one pull request's checks or
// reviews must fail the whole read rather than leave that state unknown: a
// rate limit, or a cancelled read.
func fatal(err error) bool {
	return rateLimit(err) || errors.Is(err, context.Canceled)
}

// summariseReviews takes reviews in the order they were submitted. Only
// reviews of headSHA by people with write access count, so a drive-by review
// on a public repository or a review of an earlier commit changes nothing.
// Each reviewer's latest approval, change request or dismissal counts;
// comments do not change their standing. One standing change request
// outweighs any number of approvals.
func summariseReviews(reviews []apiReview, headSHA string) forge.ReviewState {
	latest := map[string]string{}
	for _, r := range reviews {
		if r.CommitID != headSHA || r.User.Login == "" {
			continue
		}
		switch r.AuthorAssociation {
		case "OWNER", "MEMBER", "COLLABORATOR":
		default:
			continue
		}
		switch r.State {
		case "APPROVED", "CHANGES_REQUESTED", "DISMISSED":
			latest[r.User.Login] = r.State
		}
	}
	state := forge.ReviewNone
	for _, s := range latest {
		switch s {
		case "CHANGES_REQUESTED":
			return forge.ReviewChangesRequested
		case "APPROVED":
			state = forge.ReviewApproved
		}
	}
	return state
}

// checks reads check runs and commit statuses for one commit. If either
// cannot be read the state is unknown, so one bad commit or a token without
// that permission does not hide the rest of the repository. Only a fatal
// error is returned, so the caller keeps its last good data.
func (c *Client) checks(ctx context.Context, repo, sha string) (forge.CheckState, []string, bool, error) {
	runs, runsTruncated, err := listOf(ctx, c, fmt.Sprintf("/repos/%s/commits/%s/check-runs", repo, sha),
		func(p *apiCheckRuns) []apiCheckRun { return p.CheckRuns })
	var statuses []apiStatus
	statusesTruncated := false
	if err == nil {
		statuses, statusesTruncated, err = listOf(ctx, c, fmt.Sprintf("/repos/%s/commits/%s/status", repo, sha),
			func(p *apiCombinedStatus) []apiStatus { return p.Statuses })
	}
	if err != nil {
		if fatal(err) {
			return "", nil, false, err
		}
		slog.Warn("reading checks failed", "repo", repo, "sha", sha, "err", err)
		return forge.ChecksUnknown, nil, false, nil
	}
	all := runs
	for _, s := range statuses {
		run := apiCheckRun{Name: s.Context, Status: "completed", Conclusion: s.State}
		if s.State == "pending" {
			run.Status = "in_progress"
		}
		all = append(all, run)
	}
	state, failing := summarise(all)
	return state, failing, runsTruncated || statusesTruncated, nil
}

// OpenIssues lists open issues, leaving out pull requests.
func (c *Client) OpenIssues(ctx context.Context, repo string) ([]forge.Issue, bool, error) {
	issues, truncated, err := list[apiIssue](ctx, c, fmt.Sprintf("/repos/%s/issues?state=open", repo))
	if err != nil {
		return nil, false, err
	}
	out := make([]forge.Issue, 0, len(issues))
	for _, i := range issues {
		if i.PullRequest != nil {
			continue
		}
		labels := make([]string, 0, len(i.Labels))
		for _, l := range i.Labels {
			labels = append(labels, l.Name)
		}
		out = append(out, forge.Issue{
			Number:    i.Number,
			Title:     i.Title,
			URL:       i.HTMLURL,
			Author:    i.User.Login,
			Labels:    labels,
			UpdatedAt: i.UpdatedAt,
		})
	}
	return out, truncated, nil
}

// summarise reduces check runs (and statuses mapped to them) to one state. Any failed run makes the commit
// failing; otherwise any unfinished run makes it pending.
func summarise(runs []apiCheckRun) (forge.CheckState, []string) {
	if len(runs) == 0 {
		return forge.ChecksNone, nil
	}
	var failing []string
	pending := false
	for _, r := range runs {
		if r.Status != "completed" {
			pending = true
			continue
		}
		switch r.Conclusion {
		case "success", "neutral", "skipped":
		default:
			failing = append(failing, r.Name)
		}
	}
	sort.Strings(failing)
	switch {
	case len(failing) > 0:
		return forge.ChecksFailing, failing
	case pending:
		return forge.ChecksPending, nil
	}
	return forge.ChecksPassing, nil
}
