// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidRepo(t *testing.T) {
	for r, want := range map[string]bool{
		"owner/name":   true,
		"o-1/n_2.go":   true,
		"owner/..":     false,
		"./name":       false,
		"owner":        false,
		"owner/a/b":    false,
		"owner/na me":  false,
		"owner/name?x": false,
	} {
		if got := validRepo(r); got != want {
			t.Errorf("validRepo(%q) = %v, want %v", r, got, want)
		}
	}
}

func TestLoopback(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1:8080": true,
		"localhost:8080": false,
		"[::1]:8080":     true,
		":8080":          false,
		"0.0.0.0:8080":   false,
		"10.0.0.5:8080":  false,
	} {
		if got := loopback(addr); got != want {
			t.Errorf("loopback(%q) = %v, want %v", addr, got, want)
		}
	}
}

func TestCheckExposure(t *testing.T) {
	for _, c := range []struct {
		listen, header string
		ok             bool
	}{
		{"127.0.0.1:8080", "", true},
		{"[::1]:8080", "", true},
		{"localhost:8080", "", false},
		{"127.0.0.1:8080", "Tailscale-User-Login", true},
		{"0.0.0.0:8080", "X_Auth_User", true},
		{":8080", "", false},
		{"0.0.0.0:8080", "", false},
		{"10.0.0.5:8080", "", false},
		{":8080", "X-Forwarded-Email", true},
		{"0.0.0.0:8080", "X-Auth-Request-User", true},
		{":8080", "Bad Header", false},
		{"127.0.0.1:8080", "X:Y", false},
	} {
		err := checkExposure(c.listen, c.header)
		if (err == nil) != c.ok {
			t.Errorf("checkExposure(%q, %q) = %v, want ok=%v", c.listen, c.header, err, c.ok)
		}
	}
}

func TestRequireHeader(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})
	for _, c := range []struct {
		name, path, value string
		want              int
	}{
		{"", "/", "", http.StatusOK},
		{"X-Forwarded-Email", "/", "", http.StatusForbidden},
		{"X-Forwarded-Email", "/", "  ", http.StatusForbidden},
		{"X-Forwarded-Email", "/p/o/r", "", http.StatusForbidden},
		{"X-Forwarded-Email", "/static/style.css", "", http.StatusForbidden},
		{"X-Forwarded-Email", "/", "a@example.com", http.StatusOK},
		{"X-Forwarded-Email", "/healthz", "", http.StatusOK},
		{"X-Forwarded-Email", "/healthz/", "", http.StatusForbidden},
	} {
		r := httptest.NewRequest("GET", c.path, nil)
		if c.value != "" {
			r.Header.Set(c.name, c.value)
		}
		w := httptest.NewRecorder()
		requireHeader(c.name, ok).ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("requireHeader(%q) %s with %q = %d, want %d", c.name, c.path, c.value, w.Code, c.want)
		}
	}
}
