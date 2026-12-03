// SPDX-License-Identifier: AGPL-3.0-only

// Command sluice-board serves the read-only Sluice project board.
//
//	SLUICE_GITHUB_TOKEN=... sluice-board -repos owner/a,owner/b
//
// The token needs read access to the listed repositories and may be left
// unset for public ones.
//
// The board has no login of its own. It refuses to listen on anything but
// loopback unless -auth-header names a header that an authenticating proxy
// sets; see docs/board-auth.md.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/wielandtech-labs/sluice/internal/board"
	"github.com/wielandtech-labs/sluice/internal/forge/github"
)

var (
	repoPattern   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
	headerPattern = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$") // RFC 9110 token
)

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "address to listen on")
	repoList := flag.String("repos", os.Getenv("SLUICE_REPOS"), "comma-separated owner/name repositories (or SLUICE_REPOS)")
	refresh := flag.Duration("refresh", 2*time.Minute, "how often to re-read the forge")
	humanLabel := flag.String("human-label", "needs-human", "issue label that puts an issue in the inbox")
	authHeader := flag.String("auth-header", os.Getenv("SLUICE_AUTH_HEADER"), "header set by an authenticating proxy; requests without it are refused (or SLUICE_AUTH_HEADER)")
	flag.Parse()

	if err := checkExposure(*listen, *authHeader); err != nil {
		slog.Error("refusing to start", "err", err)
		os.Exit(2)
	}

	var repos []string
	for _, r := range strings.Split(*repoList, ",") {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		if !validRepo(r) {
			slog.Error("repository must be owner/name", "repo", r)
			os.Exit(2)
		}
		if !slices.Contains(repos, r) {
			repos = append(repos, r)
		}
	}
	if len(repos) == 0 {
		slog.Error("no repositories given; use -repos or SLUICE_REPOS")
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	b := board.New(github.New(os.Getenv("SLUICE_GITHUB_TOKEN")), repos, *humanLabel)
	go b.Run(ctx, *refresh)

	srv := &http.Server{
		Addr:              *listen,
		Handler:           requireHeader(*authHeader, b.Handler()),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()

	if !loopback(*listen) {
		slog.Warn("listening beyond loopback: the auth header is only trustworthy if nothing but the authenticating proxy can reach this address", "addr", *listen, "auth_header", *authHeader)
	}
	slog.Info("sluice-board listening", "addr", *listen, "repos", len(repos), "auth_header", *authHeader)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}
	<-drained
}

// validRepo reports whether r is owner/name with no path tricks.
func validRepo(r string) bool {
	if !repoPattern.MatchString(r) {
		return false
	}
	owner, name, _ := strings.Cut(r, "/")
	for _, part := range []string{owner, name} {
		if part == "." || part == ".." {
			return false
		}
	}
	return true
}

// loopback reports whether addr binds only to a loopback address. Only IP
// literals count: a name such as localhost resolves through the host's
// configuration and could bind elsewhere.
func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// checkExposure returns an error when the board would serve private
// repository data beyond this machine without an authenticating proxy in
// front of it: a non-loopback address needs authHeader.
func checkExposure(listen, authHeader string) error {
	if authHeader != "" && !headerPattern.MatchString(authHeader) {
		return fmt.Errorf("-auth-header %q is not a valid header name", authHeader)
	}
	if authHeader == "" && !loopback(listen) {
		return fmt.Errorf("%s is not a loopback address and -auth-header is not set; the board has no login of its own, so put it behind an authenticating proxy and name the header the proxy sets (see docs/board-auth.md)", listen)
	}
	return nil
}

// requireHeader refuses every request except the health check that lacks a
// non-empty header named name. The header is only as trustworthy as the
// proxy that sets it: the proxy must overwrite any copy the client sent, and
// nothing but the proxy may reach the board. An empty name disables the check.
func requireHeader(name string, next http.Handler) http.Handler {
	if name == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" && strings.TrimSpace(r.Header.Get(name)) == "" {
			http.Error(w, "forbidden: no identity from the authenticating proxy", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}
