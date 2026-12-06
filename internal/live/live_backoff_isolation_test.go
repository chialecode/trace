package live

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/subscription"
)

func TestLiveManagerStopIsolatesLiveBackoffFromNonLiveBackoff(t *testing.T) {
	t.Parallel()
	liveMgr, _, subMgr, _, _ := setupLiveTestHarness(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/room/v1/Room/get_status_info_by_uids"):
			_, _ = w.Write([]byte(`{"code":0,"data":{"20001":{"uid":20001,"room_id":55001,"short_id":0,"uname":"LiveCreator","face":"","title":"Live Room","live_status":1,"live_time":1794024000}}}`))
		case strings.HasPrefix(r.URL.Path, "/room/v1/Room/room_init"):
			_, _ = w.Write([]byte(`{"code":-352,"message":"risk control"}`))
		case strings.HasPrefix(r.URL.Path, "/xlive/web-room/v2/index/getRoomPlayInfo"):
			_, _ = w.Write([]byte(`{"code":-352,"message":"risk control"}`))
		default:
			http.NotFound(w, r)
		}
	}))

	ctx := context.Background()
	if _, err := subMgr.Upsert(subscription.Subscription{
		ID:   "sub-bili-live-iso",
		Name: "LiveCreator",
		Accounts: []subscription.AccountRef{{
			Site: string(site.Bilibili),
			UID:  "20001",
			Name: "LiveCreator",
		}},
		Rules: subscription.SubRules{
			AutoRecord: true,
		},
	}); err != nil {
		t.Fatalf("UpsertSubscription: %v", err)
	}

	// Real Bilibili auto-record path hits -352 (risk_control) -> liveMgr.recordSiteAutoStop(Bilibili, risk_control).
	liveCtx := bilibili.WithAutomaticRequests(ctx, "live")
	if _, err := liveMgr.refreshAccountsWithTTL(liveCtx, []int64{20001}, true, false, true, 0); err != nil {
		t.Fatalf("refreshAccountsWithTTL: %v", err)
	}

	if active, _ := subMgr.IsSiteLiveInBackoff(string(site.Bilibili)); !active {
		t.Fatal("real live risk_control stop must activate Bilibili live backoff")
	}
	if active, _ := subMgr.IsSiteInBackoff(string(site.Bilibili)); active {
		t.Fatal("real live risk_control stop must NOT poison non-live Bilibili site backoff")
	}
	// Without SetSiteBackoffChecker, liveMgr.isSiteInBackoff must consult IsSiteLiveInBackoff.
	if !liveMgr.isSiteInBackoff(site.Bilibili) {
		t.Fatal("liveMgr.isSiteInBackoff fallback should report true during Bilibili live backoff")
	}
	if err := subMgr.SiteAutomaticRequestAllowedFor(string(site.Bilibili), "subscription"); err != nil {
		t.Fatalf("non-live Bilibili subscription blocked by live-only backoff: %v", err)
	}

	// Reverse direction on Douyin: non-live cache_queue stop must NOT make liveMgr.isSiteInBackoff return true.
	subMgr.RecordSiteAutomaticStopFor(string(site.Douyin), "cache_queue", site.ErrKindRiskControl)
	if active, _ := subMgr.IsSiteInBackoff(string(site.Douyin)); !active {
		t.Fatal("expected non-live Douyin backoff active")
	}
	if liveMgr.isSiteInBackoff(site.Douyin) {
		t.Fatal("liveMgr.isSiteInBackoff fallback must ignore non-live Douyin backoff")
	}

	// Direct liveMgr.recordSiteAutoStop on Douyin sets live backoff without disturbing subscription clear semantics.
	subMgr.ClearSiteBackoff(string(site.Douyin))
	liveMgr.recordSiteAutoStop(site.Douyin, site.ErrKindRiskControl)
	if active, _ := subMgr.IsSiteLiveInBackoff(string(site.Douyin)); !active {
		t.Fatal("liveMgr.recordSiteAutoStop must activate Douyin live backoff")
	}
	if active, _ := subMgr.IsSiteInBackoff(string(site.Douyin)); active {
		t.Fatal("liveMgr.recordSiteAutoStop must NOT activate non-live Douyin backoff")
	}
	if !liveMgr.isSiteInBackoff(site.Douyin) {
		t.Fatal("liveMgr.isSiteInBackoff must report true after liveMgr.recordSiteAutoStop")
	}
}
