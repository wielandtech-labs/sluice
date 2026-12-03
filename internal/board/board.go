// SPDX-License-Identifier: AGPL-3.0-only

// Package board serves the read-only project board.
package board

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wielandtech-labs/sluice/pkg/forge"
)

// Project is the last known state of one repository.
type Project struct {
	Repo      string
	PRs       []forge.PullRequest
	Issues    []forge.Issue
	FetchedAt time.Time // zero until the first successful fetch
	Err       string    // last fetch error; PRs and Issues are then stale
	Truncated bool      // a list hit the forge reader's cap, so PRs, Issues or checks may be incomplete
	// RateLimitedUntil is set when the last fetch failed because the forge
	// is rate limiting; nothing is asked of it again before then.
	RateLimitedUntil time.Time
}

// InboxItem is something waiting on a human.
type InboxItem struct {
	Repo      string
	Kind      string // "PR" or "Issue"
	Number    int
	Title     string
	URL       string
	Reason    string
	UpdatedAt time.Time
}

// Board holds project state in memory and refreshes it from the forge.
type Board struct {
	forge      forge.Reader
	repos      []string
	humanLabel string

	mu       sync.RWMutex
	projects map[string]Project
}

// New returns a board for repos. Issues carrying humanLabel go to the inbox.
func New(f forge.Reader, repos []string, humanLabel string) *Board {
	b := &Board{forge: f, repos: repos, humanLabel: humanLabel, projects: map[string]Project{}}
	for _, r := range repos {
		b.projects[r] = Project{Repo: r}
	}
	return b
}

// Run refreshes every repo now and then every interval until ctx is done.
func (b *Board) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		b.Refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// refreshWorkers bounds how many repos are read at once, so a slow repo does
// not hold up the rest and the forge is not hit with one large burst.
const refreshWorkers = 4

// Refresh fetches every repo once. A failed repo keeps its previous data and
// records the error. The first rate limit ends the refresh: requests still in
// flight are cancelled and repos not yet read are not asked, since more
// requests during a secondary limit can lengthen it.
func (b *Board) Refresh(ctx context.Context) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var wg sync.WaitGroup
	slots := make(chan struct{}, refreshWorkers)
	for _, repo := range b.repos {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			b.refreshRepo(ctx, cancel, repo)
		})
	}
	wg.Wait()
}

// refreshRepo reads one repo. A rate limit cancels ctx with the limit as its
// cause; a repo skipped or cancelled because of it records that limit.
func (b *Board) refreshRepo(ctx context.Context, cancel context.CancelCauseFunc, repo string) {
	var (
		prs                           []forge.PullRequest
		issues                        []forge.Issue
		prsTruncated, issuesTruncated bool
	)
	err := context.Cause(ctx)
	if err != nil && !rateLimit(err) {
		return // shutting down; leave the project as it was
	}
	if err == nil {
		prs, prsTruncated, err = b.forge.OpenPullRequests(ctx, repo)
	}
	if err == nil {
		issues, issuesTruncated, err = b.forge.OpenIssues(ctx, repo)
	}
	if rateLimit(err) {
		cancel(err)
	} else if cause := context.Cause(ctx); errors.Is(err, context.Canceled) && rateLimit(cause) {
		err = cause
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	p := b.projects[repo]
	if err != nil {
		was := p.RateLimitedUntil
		p.Err = err.Error()
		p.RateLimitedUntil = time.Time{}
		if rl, ok := errors.AsType[*forge.RateLimitError](err); ok {
			p.RateLimitedUntil = rl.Until
		}
		// While blocked every tick fails the same way; log each limit once.
		if p.RateLimitedUntil.IsZero() || !p.RateLimitedUntil.Equal(was) {
			slog.Warn("refresh failed", "repo", repo, "err", err)
		}
	} else {
		p = Project{Repo: repo, PRs: prs, Issues: issues, FetchedAt: time.Now(), Truncated: prsTruncated || issuesTruncated}
	}
	b.projects[repo] = p
}

func rateLimit(err error) bool {
	_, ok := errors.AsType[*forge.RateLimitError](err)
	return ok
}

// Projects returns all projects in configured order.
func (b *Board) Projects() []Project {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]Project, 0, len(b.repos))
	for _, r := range b.repos {
		out = append(out, b.projects[r])
	}
	return out
}

// Project returns one project by "owner/name".
func (b *Board) Project(repo string) (Project, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	p, ok := b.projects[repo]
	return p, ok
}

// Inbox returns everything waiting on a human, most recently updated first.
func (b *Board) Inbox() []InboxItem {
	var items []InboxItem
	for _, p := range b.Projects() {
		items = append(items, inboxFor(p, b.humanLabel)...)
	}
	sort.SliceStable(items, func(i, j int) bool { return items[i].UpdatedAt.After(items[j].UpdatedAt) })
	return items
}

// inboxFor applies the inbox rules to one project. A non-draft pull request
// needs a human when its checks fail, when it is approved and can be merged,
// or when nobody has reviewed its head commit yet. Draft pull requests, pull
// requests whose checks are still running or unknown, and pull requests whose
// reviews are unknown or request changes to the head commit (those wait on the
// author until the next push) are left out. An issue needs a human
// when it carries humanLabel.
func inboxFor(p Project, humanLabel string) []InboxItem {
	var items []InboxItem
	for _, pr := range p.PRs {
		if pr.Draft || pr.Checks == forge.ChecksPending || pr.Checks == forge.ChecksUnknown {
			continue
		}
		var reason string
		switch {
		case pr.Checks == forge.ChecksFailing:
			reason = "checks failing: " + strings.Join(pr.FailingChecks, ", ")
		case pr.Review == forge.ReviewChangesRequested, pr.Review == forge.ReviewUnknown:
			continue
		case pr.Review == forge.ReviewApproved:
			reason = "approved, ready to merge"
		case pr.Checks == forge.ChecksNone:
			reason = "ready for review, no checks ran"
		default:
			reason = "ready for review"
		}
		items = append(items, InboxItem{p.Repo, "PR", pr.Number, pr.Title, pr.URL, reason, pr.UpdatedAt})
	}
	for _, is := range p.Issues {
		if slices.Contains(is.Labels, humanLabel) {
			items = append(items, InboxItem{p.Repo, "Issue", is.Number, is.Title, is.URL, "labelled " + humanLabel, is.UpdatedAt})
		}
	}
	return items
}
