package site

import (
	"fmt"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestCanonicalHostKey(t *testing.T) {
	t.Parallel()
	cases := []struct {
		raw  string
		want string
	}{
		{"https://UPOS-SZ-MIRRORHW.bilivideo.com/v.m4s", "upos-sz-mirrorhw.bilivideo.com"},
		{"https://UPOS-SZ-MIRRORHW.bilivideo.com:443/v.m4s", "upos-sz-mirrorhw.bilivideo.com"},
		{"http://edge.example.com:80/seg.m4s", "edge.example.com"},
		{"http://127.0.0.1:54321/live.flv", "127.0.0.1:54321"},
		{"https://[::1]:443/seg.m4s", "::1"},
		{"https://[::1]:8443/seg.m4s", "[::1]:8443"},
		{"", ""},
		{"://bad", ""},
		{"/relative/only", ""},
	}
	for _, tc := range cases {
		if got := CanonicalHostKey(tc.raw); got != tc.want {
			t.Errorf("CanonicalHostKey(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
	if got := CanonicalHostKeyFromURL(nil); got != "" {
		t.Errorf("CanonicalHostKeyFromURL(nil) = %q, want empty", got)
	}
	u, _ := url.Parse("https://Mirror.Example.COM:443/path")
	if got := CanonicalHostKeyFromURL(u); got != "mirror.example.com" {
		t.Errorf("CanonicalHostKeyFromURL = %q, want mirror.example.com", got)
	}
}

func TestHostCooldownOrderTTLPerSiteIsolationRecoveryAndEviction(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	hc := NewHostCooldown(HostCooldownOptions{
		MaxEntries: 4,
		Now:        nowFn,
	})

	u1 := "https://mirror-a.bilivideo.com/v.m4s"
	u2 := "https://mirror-b.bilivideo.com/v.m4s"
	u3 := "https://mirror-c.bilivideo.com/v.m4s"

	// Healthy fast path preserves original order.
	if got := hc.OrderURLs(Bilibili, []string{u1, u2, u3}); !slices.Equal(got, []string{u1, u2, u3}) {
		t.Fatalf("healthy order = %v, want [%s %s %s]", got, u1, u2, u3)
	}

	// Recording :443 failure normalizes to bare hostname and deprioritizes only on that site.
	hc.NoteFailure(Bilibili, "https://MIRROR-A.bilivideo.com:443/v.m4s", 15*time.Minute)
	if !hc.IsCooled(Bilibili, u1) {
		t.Fatal("expected mirror-a cooled on bilibili")
	}
	if hc.IsCooled(Douyin, u1) {
		t.Fatal("bilibili cooldown must not leak to douyin")
	}
	if got := hc.OrderURLs(Bilibili, []string{u1, u2, u3}); !slices.Equal(got, []string{u2, u3, u1}) {
		t.Fatalf("bilibili order after mirror-a fail = %v, want [u2 u3 u1]", got)
	}
	if got := hc.OrderURLs(Douyin, []string{u1, u2, u3}); !slices.Equal(got, []string{u1, u2, u3}) {
		t.Fatalf("douyin order leaked bilibili cooldown: %v", got)
	}

	// Shorter TTL on same host must NOT shorten longer active cooldown.
	advance(1 * time.Minute)
	hc.NoteFailure(Bilibili, u1, 5*time.Minute)
	hc.NoteFailure(Bilibili, u2, 5*time.Minute) // expires at t+6m, earlier than u1's t+15m
	// Among cooled hosts, earliest expiry comes first: u3 (healthy), u2 (exp t+6m), u1 (exp t+15m).
	if got := hc.OrderURLs(Bilibili, []string{u1, u2, u3}); !slices.Equal(got, []string{u3, u2, u1}) {
		t.Fatalf("cooled ordering = %v, want [u3 u2 u1]", got)
	}

	// Advance past u2's 5m TTL (t+7m): u2 recovers while u1's 15m TTL stays active.
	advance(6 * time.Minute)
	if got := hc.OrderURLs(Bilibili, []string{u1, u2, u3}); !slices.Equal(got, []string{u2, u3, u1}) {
		t.Fatalf("after u2 expiry order = %v, want [u2 u3 u1]", got)
	}

	// NoteHealthy immediately clears active cooldown.
	hc.NoteHealthy(Bilibili, u1)
	if hc.IsCooled(Bilibili, u1) {
		t.Fatal("NoteHealthy did not clear u1 cooldown")
	}
	if got := hc.OrderURLs(Bilibili, []string{u1, u2, u3}); !slices.Equal(got, []string{u1, u2, u3}) {
		t.Fatalf("after recovery order = %v, want [u1 u2 u3]", got)
	}

	// Bounded capacity evicts earliest expiring / earliest recorded entries cleanly.
	for i := 0; i < 8; i++ {
		advance(time.Second)
		hc.NoteFailure(Bilibili, fmt.Sprintf("https://edge-%02d.bilivideo.com/v.m4s", i), 5*time.Minute)
	}
	if gotLen := hc.Len(); gotLen != 4 {
		t.Fatalf("Len() = %d, want 4", gotLen)
	}
	if hc.IsHostCooled(Bilibili, "edge-00.bilivideo.com") || hc.IsHostCooled(Bilibili, "edge-03.bilivideo.com") {
		t.Fatal("expected oldest entries evicted when exceeding MaxEntries")
	}
	if !hc.IsHostCooled(Bilibili, "edge-04.bilivideo.com") || !hc.IsHostCooled(Bilibili, "edge-07.bilivideo.com") {
		t.Fatal("expected newest entries retained under MaxEntries cap")
	}
}

func TestHostCooldownCustomHostKeyAndNoteFailureHostAtOrderIndependence(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
	hostOnly := func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil {
			return ""
		}
		return u.Hostname()
	}

	hc := NewHostCooldown(HostCooldownOptions{
		HostKey: hostOnly,
		Now:     func() time.Time { return now },
	})
	tOld := now.Add(-2 * time.Minute)
	tNew := now.Add(-1 * time.Minute)
	// Recording newer then older preserves the later expiry/timestamp regardless of order.
	hc.NoteFailureHostAt(Bilibili, "host-a.cdn", tNew, 5*time.Minute)
	hc.NoteFailureHostAt(Bilibili, "host-a.cdn", tOld, 5*time.Minute)
	hc.NoteFailureHostAt(Bilibili, "host-b.cdn", tOld, 5*time.Minute)
	// Already-expired historical record is ignored.
	hc.NoteFailureHostAt(Bilibili, "host-expired.cdn", now.Add(-10*time.Minute), 5*time.Minute)

	got := hc.OrderURLs(Bilibili, []string{
		"http://host-a.cdn:8081/live.flv",
		"http://host-b.cdn:8082/live.flv",
		"http://host-expired.cdn:8083/live.flv",
	})
	want := []string{
		"http://host-expired.cdn:8083/live.flv",
		"http://host-b.cdn:8082/live.flv",
		"http://host-a.cdn:8081/live.flv",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("custom hostKey order = %v, want %v", got, want)
	}
}

func TestHostCooldownZeroValueNilSafeAndConcurrent(t *testing.T) {
	t.Parallel()
	var nilHC *HostCooldown
	nilHC.NoteFailure(Bilibili, "https://a.example.com/x", time.Minute)
	nilHC.NoteHealthy(Bilibili, "https://a.example.com/x")
	if nilHC.IsCooled(Bilibili, "https://a.example.com/x") || nilHC.Len() != 0 {
		t.Fatal("nil HostCooldown must be no-op")
	}
	urls := []string{"https://a.example.com/1", "https://b.example.com/2"}
	if got := nilHC.OrderURLs(Bilibili, urls); !slices.Equal(got, urls) {
		t.Fatalf("nil OrderURLs = %v", got)
	}

	var zeroHC HostCooldown
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 64; i++ {
				u := fmt.Sprintf("https://h-%d-%d.example.com/v.m4s", id, i%16)
				zeroHC.NoteFailure(Bilibili, u, time.Minute)
				_ = zeroHC.OrderURLs(Bilibili, []string{u, "https://healthy.example.com/v.m4s"})
				_ = zeroHC.IsCooled(Bilibili, u)
				if i%3 == 0 {
					zeroHC.NoteHealthy(Bilibili, u)
				}
			}
		}(g)
	}
	wg.Wait()
	if zeroHC.Len() > DefaultHostCooldownMaxEntries {
		t.Fatalf("zero-value HostCooldown exceeded default cap: %d", zeroHC.Len())
	}
}

func TestPruneBoundedHostTimestamps(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	m := map[string]time.Time{
		"expired": now.Add(-6 * time.Minute),
		"h1":      now.Add(-4 * time.Minute),
		"h2":      now.Add(-3 * time.Minute),
		"h3":      now.Add(-2 * time.Minute),
		"h4":      now.Add(-1 * time.Minute),
	}
	PruneBoundedHostTimestamps(m, now, 5*time.Minute, 2)
	if len(m) != 2 {
		t.Fatalf("len = %d, want 2 (%v)", len(m), m)
	}
	if _, ok := m["h3"]; !ok {
		t.Fatalf("expected h3 retained, got %v", m)
	}
	if _, ok := m["h4"]; !ok {
		t.Fatalf("expected h4 retained, got %v", m)
	}
}
