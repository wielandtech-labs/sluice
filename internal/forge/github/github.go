// SPDX-License-Identifier: AGPL-3.0-only

// Package github implements forge.Reader against the GitHub REST API.
package github

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/wielandtech-labs/sluice/pkg/forge"
)

// Lists are read pageSize items at a time, up to maxPages pages.
const (
	pageSize = 100
	maxPages = 10
)

// Client reads from GitHub. Token may be empty for public repositories.
type Client struct {
	BaseURL string // e.g. https://api.github.com, no trailing slash
	Token   string
	HTTP    *http.Client
}

// New returns a client for github.com.
func New(token string) *Client {
	return &Client{
		BaseURL: "https://api.github.com",
		Token:   token,
		HTTP:    &http.Client{Timeout: 20 * time.Second},
	}
}

func (c *Client) get(ctx context.Context, path string, out any) error {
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
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("GET %s: %s: %s", path, resp.Status, strings.TrimSpace(string(body)))
	}
	return json.NewDecoder(resp.Body).Decode(out)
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
	for _, p := range pulls {
		state, failing, checksTruncated := c.checks(ctx, repo, p.Head.SHA)
		review, reviewsTruncated := c.review(ctx, repo, p.Number, p.Head.SHA)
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
	return out, truncated, nil
}

// review reads the reviews on one pull request. If they cannot be read the
// state is unknown.
func (c *Client) review(ctx context.Context, repo string, number int, headSHA string) (forge.ReviewState, bool) {
	reviews, truncated, err := list[apiReview](ctx, c, fmt.Sprintf("/repos/%s/pulls/%d/reviews", repo, number))
	if err != nil {
		slog.Warn("reading reviews failed", "repo", repo, "pr", number, "err", err)
		return forge.ReviewUnknown, false
	}
	return summariseReviews(reviews, headSHA), truncated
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
// that permission does not hide the rest of the repository.
func (c *Client) checks(ctx context.Context, repo, sha string) (forge.CheckState, []string, bool) {
	runs, runsTruncated, err := listOf(ctx, c, fmt.Sprintf("/repos/%s/commits/%s/check-runs", repo, sha),
		func(p *apiCheckRuns) []apiCheckRun { return p.CheckRuns })
	var statuses []apiStatus
	statusesTruncated := false
	if err == nil {
		statuses, statusesTruncated, err = listOf(ctx, c, fmt.Sprintf("/repos/%s/commits/%s/status", repo, sha),
			func(p *apiCombinedStatus) []apiStatus { return p.Statuses })
	}
	if err != nil {
		slog.Warn("reading checks failed", "repo", repo, "sha", sha, "err", err)
		return forge.ChecksUnknown, nil, false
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
	return state, failing, runsTruncated || statusesTruncated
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
