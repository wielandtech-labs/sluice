// SPDX-License-Identifier: Apache-2.0

// Package forge defines the read-only view of a code forge that Sluice needs.
// Implementations live under internal/forge.
package forge

import (
	"context"
	"time"
)

// RateLimitError means the forge refused requests until Until. A reader that
// returns it does not ask the forge again before then.
type RateLimitError struct {
	Until time.Time
}

func (e *RateLimitError) Error() string {
	return "rate limited by the forge until " + e.Until.UTC().Format(time.RFC3339)
}

// CheckState summarises all check runs and commit statuses on a commit.
type CheckState string

const (
	ChecksPassing CheckState = "passing"
	ChecksFailing CheckState = "failing"
	ChecksPending CheckState = "pending"
	ChecksNone    CheckState = "none"
	// ChecksUnknown means the forge could not be asked.
	ChecksUnknown CheckState = "unknown"
)

// ReviewState summarises the reviews of a pull request's head commit by
// people with write access, taking each reviewer's latest approval or change
// request. Reviews of earlier commits do not count.
type ReviewState string

const (
	ReviewNone             ReviewState = "none"
	ReviewApproved         ReviewState = "approved"
	ReviewChangesRequested ReviewState = "changes requested"
	// ReviewUnknown means the forge could not be asked.
	ReviewUnknown ReviewState = "unknown"
)

// PullRequest is an open pull request and the check state of its head commit.
type PullRequest struct {
	Number        int
	Title         string
	URL           string
	Author        string
	HeadSHA       string
	Draft         bool
	UpdatedAt     time.Time
	Checks        CheckState
	FailingChecks []string
	Review        ReviewState
}

// Issue is an open issue. Pull requests are never returned as issues.
type Issue struct {
	Number    int
	Title     string
	URL       string
	Author    string
	Labels    []string
	UpdatedAt time.Time
}

// Reader reads project state from a forge. repo is "owner/name".
// truncated is true when a list hit the reader's cap, so the result may be
// incomplete: for pull requests this includes the check runs, commit statuses
// and reviews read for each one. While the forge is rate limiting, both
// return a *RateLimitError.
type Reader interface {
	OpenPullRequests(ctx context.Context, repo string) (prs []PullRequest, truncated bool, err error)
	OpenIssues(ctx context.Context, repo string) (issues []Issue, truncated bool, err error)
}
