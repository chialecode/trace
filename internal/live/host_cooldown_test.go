package live

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"trace.invalid/trace/internal/site"
)

func TestLiveSessionHostCooldownBoundedEvictionAndCrossSessionOrdering(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	mgr := &Manager{
		nowFunc:     func() time.Time { return now },
		failedHosts: make(map[string]time.Time),
	}
	sess1 := &recordSession{siteID: string(site.Bilibili), failedHosts: make(map[string]time.Time)}
	sess2 := &recordSession{siteID: string(site.Bilibili), failedHosts: make(map[string]time.Time)}
	sessDY := &recordSession{siteID: string(site.Douyin), failedHosts: make(map[string]time.Time)}

	// 1. Bounded capacity: inserting > liveFailedHostMaxEntries caps both session and manager maps.
	for i := 0; i < liveFailedHostMaxEntries+32; i++ {
		now = now.Add(time.Millisecond)
		mgr.noteSessionFailedHost(sess1, fmt.Sprintf("https://edge-%04d.bilivideo.com/live/s.m3u8", i))
	}
	if len(sess1.failedHosts) > liveFailedHostMaxEntries || len(mgr.failedHosts) > liveFailedHostMaxEntries {
		t.Fatalf("failed host maps exceeded cap %d: sess=%d mgr=%d",
			liveFailedHostMaxEntries, len(sess1.failedHosts), len(mgr.failedHosts))
	}
	if _, oldestKept := sess1.failedHosts["edge-0000.bilivideo.com"]; oldestKept {
		t.Fatal("expected oldest host evicted from sess1.failedHosts")
	}
	newestHost := fmt.Sprintf("edge-%04d.bilivideo.com", liveFailedHostMaxEntries+31)
	if _, newestKept := sess1.failedHosts[newestHost]; !newestKept {
		t.Fatalf("expected newest host %s retained in sess1.failedHosts", newestHost)
	}

	// 2. Cross-session per-site isolation and ordering via site.HostCooldown.
	now = now.Add(failedHostTTL + time.Second) // expire earlier batch
	uA := "https://node-a.bilivideo.com:8443/live/1.m3u8"
	uB := "https://node-b.bilivideo.com/live/1.m3u8"
	uC := "https://node-c.bilivideo.com/live/1.m3u8"
	mgr.noteSessionFailedHost(sess1, uA)
	now = now.Add(10 * time.Second)
	mgr.noteSessionFailedHost(sess2, uB)

	// On bilibili sess2: uC healthy first, then uA (older failure), then uB (newer failure).
	if got := mgr.orderSessionURLs(sess2, []string{uB, uA, uC}); !slices.Equal(got, []string{uC, uA, uB}) {
		t.Fatalf("bilibili cross-session order = %v, want [uC uA uB]", got)
	}
	// On douyin sessDY: bilibili cooldowns must NOT leak.
	if got := mgr.orderSessionURLs(sessDY, []string{uB, uA, uC}); !slices.Equal(got, []string{uB, uA, uC}) {
		t.Fatalf("douyin order leaked bilibili cooldowns: %v", got)
	}

	// Recovery clears both session and manager tables.
	mgr.noteSessionHealthyHost(sess1, uA)
	if got := mgr.orderSessionURLs(sess2, []string{uB, uA, uC}); !slices.Equal(got, []string{uA, uC, uB}) {
		t.Fatalf("after uA recovery order = %v, want [uA uC uB]", got)
	}
}
