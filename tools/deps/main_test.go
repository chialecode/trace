package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestEscapePath(t *testing.T) {
	if got := escapePath("github.com/Eyevinn/mp4ff"); got != "github.com/!eyevinn/mp4ff" {
		t.Fatalf("escapePath = %q", got)
	}
}

func TestStable(t *testing.T) {
	for v, want := range map[string]bool{
		"v1.2.3": true, "1.27.4": true,
		"v1.2.3-rc.1": false, "v0.0.0-20260101000000-abcdef123456": false, "v2.0.0+incompatible": false, "v1.2": false,
	} {
		if _, ok := stable(v); ok != want {
			t.Errorf("stable(%q) = %v, want %v", v, ok, want)
		}
	}
	a, _ := stable("v0.9.10")
	b, _ := stable("v0.10.0")
	if !less(a, b) || less(b, a) {
		t.Fatal("versions must compare by number, not as text")
	}
}

func TestReviewByExpired(t *testing.T) {
	now := time.Date(2026, 11, 20, 15, 30, 0, 0, time.UTC)
	cases := []struct {
		name        string
		reviewBy    string
		wantExpired bool
	}{
		{"future date valid", "2026-12-01", false},
		{"today valid", "2026-11-20", false},
		{"yesterday expired", "2026-11-19", true},
		{"empty expired", "", true},
		{"TBD malformed rejected", "TBD", true},
		{"never malformed rejected", "never", true},
		{"invalid calendar date rejected", "2026-13-40", true},
		{"wrong format rejected", "2026/12/01", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := reviewByExpired(tc.reviewBy, now)
			if got != tc.wantExpired {
				t.Fatalf("reviewByExpired(%q) = (%v, %q), want %v", tc.reviewBy, got, reason, tc.wantExpired)
			}
		})
	}
}

func TestParseGoProxy(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"", defaultGoProxy},
		{"direct", defaultGoProxy},
		{"off", defaultGoProxy},
		{"https://goproxy.cn,direct", "https://goproxy.cn"},
		{"https://goproxy.cn/|https://proxy.golang.org,direct", "https://goproxy.cn"},
		{"file:///tmp/cache,http://127.0.0.1:8080/proxy/,direct", "http://127.0.0.1:8080/proxy"},
		{"direct,https://proxy.example.com/go", "https://proxy.example.com/go"},
	}
	for _, tc := range cases {
		if got := parseGoProxy(tc.raw); got != tc.want {
			t.Errorf("parseGoProxy(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestNewestStableUsesConfiguredProxyWithoutCooldown(t *testing.T) {
	now := time.Now().UTC()
	fresh := now.Add(-2 * time.Hour).Format(time.RFC3339)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/example.com/!mod/@v/list":
			fmt.Fprintln(w, "v1.0.0")
			fmt.Fprintln(w, "v1.1.0")
			fmt.Fprintln(w, "v1.2.0")
			fmt.Fprintln(w, "v1.3.0-rc.1")
		case "/example.com/!mod/@v/v1.2.0.info":
			fmt.Fprintf(w, `{"Version":"v1.2.0","Time":%q}`, fresh)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	got, err := newestStable(srv.URL, "example.com/Mod", "v1.0.0", moduleTime(srv.URL, "example.com/Mod"))
	if err != nil {
		t.Fatalf("newestStable: %v", err)
	}
	if got == nil || got.version != "v1.2.0" || got.days != 0 {
		t.Fatalf("newest = %+v, want v1.2.0 (0 days, no age wait)", got)
	}
}

func TestAgeDays(t *testing.T) {
	if got := ageDays(time.Time{}); got != 0 {
		t.Fatalf("ageDays(zero) = %d, want 0", got)
	}
	if got := ageDays(time.Now().Add(48 * time.Hour)); got != 0 {
		t.Fatalf("ageDays(future) = %d, want 0", got)
	}
	if got := ageDays(time.Now().Add(-50 * time.Hour)); got != 2 {
		t.Fatalf("ageDays(-50h) = %d, want 2", got)
	}
}

func TestEmitJSONLineSanitizesControlChars(t *testing.T) {
	var buf bytes.Buffer
	emitJSONLine(&buf, map[string]any{
		"status": "failed",
		"error":  "bad \x1b[31m \x07 \x7f \u009b31m",
	})
	raw := buf.String()
	for _, bad := range []string{"\x1b", "\x07", "\x7f", "\u009b"} {
		if strings.Contains(raw, bad) {
			t.Fatalf("emitJSONLine leaked control char %q: %q", bad, raw)
		}
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		t.Fatalf("emitJSONLine invalid JSON: %v (%s)", err, raw)
	}
	if decoded["status"] != "failed" {
		t.Fatalf("decoded = %+v", decoded)
	}
}
