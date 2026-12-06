package service

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/subscription"
)

type douyinFollowingImportHarness struct {
	b         *Backend
	biliReqs  atomic.Int64
	dyReqs    atomic.Int64
	dyMode    atomic.Value // "", "empty", "shell", "captcha", "rate_limit", "auth_expired", "network", "null_last_page"
	dyCloseFn func()
	mu        sync.Mutex
	dyCursors []string
}

const (
	dyImportSelfSecUID       = "MS4wLjABAAAA_synth_self_dy_import_001"
	dyImportOwnedSecUID      = "MS4wLjABAAAA_synth_dy_owned__00000001"
	dyImportNew1SecUID       = "MS4wLjABAAAA_synth_dy_new__0000000002"
	dyImportNew2SecUID       = "MS4wLjABAAAA_synth_dy_new__0000000003"
	dyImportUnselectedSecUID = "MS4wLjABAAAA_synth_dy_unselected_0004"

	dyImportSentinelOwnedName  = "SENTINEL_DY_IMPORT_OWNED_NAME_7101"
	dyImportSentinelNew1Name   = "SENTINEL_DY_IMPORT_NEW1_NAME_7102"
	dyImportSentinelNew1Sign   = "SENTINEL_DY_IMPORT_NEW1_SIGN_7103"
	dyImportSentinelNew2Name   = "SENTINEL_DY_IMPORT_NEW2_NAME_7104"
	dyImportSentinelUnselected = "SENTINEL_DY_IMPORT_UNSELECTED_7105"
	dyImportSentinelSignedSig  = "SYNTH_DY_IMPORT_AVATAR_SIG_7106"
)

func newDouyinFollowingImportHarness(t *testing.T) *douyinFollowingImportHarness {
	t.Helper()
	h := &douyinFollowingImportHarness{}
	h.dyMode.Store("")

	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.biliReqs.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"自己","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/relation/tags":
			fmt.Fprint(w, `{"code":0,"data":[{"tagid":-10,"name":"特别关注","count":1}]}`)
		case "/x/relation/followings":
			fmt.Fprint(w, `{"code":0,"data":{"total":1,"list":[{"mid":12345,"uname":"B站UP"}]}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(biliSrv.Close)

	var dySrv *httptest.Server
	dySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.dyReqs.Add(1)
		if r.URL.Path == "/aweme/v1/web/user/profile/self/" {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("cookie_ttwidinfo_webid", "7312345678901234567")
			fmt.Fprintf(w, `{"status_code":0,"user":{"uid":"88001122","sec_uid":%q,"unique_id":"self_dy","nickname":"自己抖音"}}`, dyImportSelfSecUID)
			return
		}
		if r.URL.Path != "/aweme/v1/web/user/following/list/" {
			http.NotFound(w, r)
			return
		}
		maxTime := r.URL.Query().Get("max_time")
		h.mu.Lock()
		h.dyCursors = append(h.dyCursors, maxTime)
		h.mu.Unlock()

		mode := h.dyMode.Load().(string)
		switch mode {
		case "empty":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status_code":0,"followings":[],"has_more":0,"min_time":0,"total":0}`)
			return
		case "shell":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status_code":0}`)
			return
		case "captcha":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html>验证码中间页</html>`)
			return
		case "rate_limit":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{}`)
			return
		case "auth_expired":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"status_code":2483,"status_msg":"请先登录"}`)
			return
		case "network":
			hj, ok := w.(http.Hijacker)
			if ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
					return
				}
			}
			http.Error(w, "network", http.StatusBadGateway)
			return
		case "null_last_page":
			w.Header().Set("Content-Type", "application/json")
			if maxTime == "" {
				fmt.Fprintf(w, `{"status_code":0,"followings":[{"uid":"1","sec_uid":%q,"nickname":"第一页抖音作者","unique_id":"dy_p1"}],"has_more":1,"min_time":1700001000,"total":1}`, dyImportNew1SecUID)
				return
			}
			fmt.Fprint(w, `{"status_code":0,"followings":null,"has_more":0,"min_time":0,"total":1}`)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		switch maxTime {
		case "":
			fmt.Fprintf(w, `{"status_code":0,"followings":[
				{"uid":"101","sec_uid":%q,"nickname":%q,"unique_id":"dy_owned_1","signature":"已订阅签名","avatar_thumb":{"url_list":["https://p3-pc.douyinpic.com/owned.jpeg?x-expires=1&x-signature=%s"]}},
				{"uid":"102","sec_uid":%q,"nickname":%q,"unique_id":"dy_new_1","signature":"%s\n第二行签名","avatar_thumb":{"url_list":["https://p3-pc.douyinpic.com/new1.jpeg?x-expires=1&x-signature=%s"]}},
				{"uid":"104","sec_uid":%q,"nickname":%q,"unique_id":"dy_unsel_4","signature":"未选中作者"}
			],"has_more":true,"min_time":1700000000,"max_time":1700009999,"total":4}`,
				dyImportOwnedSecUID, dyImportSentinelOwnedName, dyImportSentinelSignedSig,
				dyImportNew1SecUID, dyImportSentinelNew1Name, dyImportSentinelNew1Sign, dyImportSentinelSignedSig,
				dyImportUnselectedSecUID, dyImportSentinelUnselected,
			)
		case "1700000000":
			// Intentionally repeat dyImportNew1SecUID to verify cross-page deduplication.
			fmt.Fprintf(w, `{"status_code":0,"follow_list":[
				{"uid":"102","sec_uid":%q,"nickname":%q,"unique_id":"dy_new_1"},
				{"uid":"103","sec_uid":%q,"nickname":%q,"unique_id":"","short_id":"889900","signature":"第二页签名"}
			],"has_more":false,"min_time":1690000000,"total":4}`,
				dyImportNew1SecUID, dyImportSentinelNew1Name,
				dyImportNew2SecUID, dyImportSentinelNew2Name,
			)
		default:
			fmt.Fprint(w, `{"status_code":0,"followings":[],"has_more":false,"min_time":0,"total":4}`)
		}
	}))
	h.dyCloseFn = dySrv.Close
	t.Cleanup(dySrv.Close)

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase:      biliSrv.URL,
				PassportBase: biliSrv.URL,
				WWWBase:      biliSrv.URL,
				SpaceBase:    biliSrv.URL,
				DynamicBase:  biliSrv.URL,
				LiveAPIBase:  biliSrv.URL,
				LiveWebBase:  biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
		DouyinOpts: douyin.ClientOptions{
			Endpoints: douyin.Endpoints{
				ProfileSelf:  dySrv.URL + "/aweme/v1/web/user/profile/self/",
				ProfileOther: dySrv.URL + "/aweme/v1/web/user/profile/other/",
				AwemePost:    dySrv.URL + "/aweme/v1/web/aweme/post/",
				AwemeDetail:  dySrv.URL + "/aweme/v1/web/aweme/detail/",
			},
			MinInterval:    -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	h.b = b
	return h
}

func (h *douyinFollowingImportHarness) loginDouyin(t *testing.T) {
	t.Helper()
	if _, err := h.b.LoginWithCookie(context.Background(), "douyin", "sessionid=synth_dy_imp; ttwid=synth_ttwid; UIFID=synth_uifid", ""); err != nil {
		t.Fatalf("login douyin: %v", err)
	}
}

func (h *douyinFollowingImportHarness) loginBilibili(t *testing.T) {
	t.Helper()
	if _, err := h.b.LoginWithCookie(context.Background(), "bilibili", "SESSDATA=synth_bili_imp; bili_jct=csrf; DedeUserID=778899", ""); err != nil {
		t.Fatalf("login bilibili: %v", err)
	}
}

func scanTreeForStrings(t *testing.T, root string, forbidden []string) {
	t.Helper()
	if root == "" {
		return
	}
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		raw, rErr := os.ReadFile(path)
		if rErr != nil {
			return nil
		}
		text := string(raw)
		for _, needle := range forbidden {
			if strings.Contains(text, needle) {
				t.Errorf("forbidden sentinel %q leaked into %s", needle, path)
			}
		}
		return nil
	})
}

func TestDouyinFollowingImportPaginationDedupImportAndPrivacy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newDouyinFollowingImportHarness(t)

	// 1. Logged out: all following import endpoints reject with ErrKindAuthRequired and 0 HTTP calls.
	if _, err := h.b.FollowingGroups(ctx, "douyin"); !site.IsKind(err, site.ErrKindAuthRequired) {
		t.Fatalf("FollowingGroups(douyin) logged out err = %v, want auth_required", err)
	}
	if _, err := h.b.FollowingCreatorsPage(ctx, "douyin", "", 1); !site.IsKind(err, site.ErrKindAuthRequired) {
		t.Fatalf("FollowingCreatorsPage(douyin) logged out err = %v, want auth_required", err)
	}
	if _, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", ""); !site.IsKind(err, site.ErrKindAuthRequired) {
		t.Fatalf("FollowingCreatorsPageWithCursor(douyin) logged out err = %v, want auth_required", err)
	}
	if _, err := h.b.ImportFollowingCreators("douyin", []FollowingCreatorDTO{{Site: "douyin", UID: dyImportNew1SecUID, Name: "甲"}}, subscription.DefaultSubRules()); !site.IsKind(err, site.ErrKindAuthRequired) {
		t.Fatalf("ImportFollowingCreators(douyin) logged out err = %v, want auth_required", err)
	}
	if h.dyReqs.Load() != 0 {
		t.Fatalf("logged-out calls sent %d HTTP requests, want 0", h.dyReqs.Load())
	}

	// 2. Login Douyin & pre-subscribe dyImportOwnedSecUID.
	h.loginDouyin(t)
	if _, err := h.b.CreateSubscription(
		"已有抖音订阅",
		"",
		[]subscription.AccountRef{{Site: "douyin", UID: dyImportOwnedSecUID, Name: "旧名"}},
		subscription.SubRules{},
	); err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	// 3. FollowingGroups("douyin") returns nil with 0 HTTP requests.
	reqsBeforeGroups := h.dyReqs.Load()
	grps, err := h.b.FollowingGroups(ctx, "douyin")
	if err != nil || len(grps) != 0 || h.dyReqs.Load() != reqsBeforeGroups {
		t.Fatalf("FollowingGroups(douyin) = %+v err=%v deltaReqs=%d, want nil,nil,0", grps, err, h.dyReqs.Load()-reqsBeforeGroups)
	}

	// 4. Cursor pagination + cross-page deduplication + ownership flags.
	fp1, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", "")
	if err != nil {
		t.Fatalf("FollowingCreatorsPageWithCursor page 1: %v", err)
	}
	if fp1.Site != "douyin" || !fp1.HasMore || fp1.NextCursor != "1700000000" || fp1.Total != 4 || fp1.GroupsEnabled || len(fp1.Items) != 3 {
		t.Fatalf("fp1 = %+v", fp1)
	}
	if !fp1.Items[0].Subscribed || fp1.Items[0].OwnerSubName != "已有抖音订阅" {
		t.Fatalf("owned creator metadata wrong: %+v", fp1.Items[0])
	}
	if fp1.Items[1].Subscribed || fp1.Items[1].UID != dyImportNew1SecUID || fp1.Items[1].UniqueID != "dy_new_1" || fp1.Items[1].Sign != dyImportSentinelNew1Sign {
		t.Fatalf("new1 creator metadata wrong: %+v", fp1.Items[1])
	}

	fp2, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", fp1.NextCursor)
	if err != nil {
		t.Fatalf("FollowingCreatorsPageWithCursor page 2: %v", err)
	}
	if fp2.HasMore || fp2.NextCursor != "" || len(fp2.Items) != 1 {
		t.Fatalf("fp2 (deduped) = %+v, want 1 deduped item and HasMore=false", fp2)
	}
	if fp2.Items[0].UID != dyImportNew2SecUID || fp2.Items[0].UniqueID != "889900" {
		t.Fatalf("fp2 item = %+v", fp2.Items[0])
	}

	// 5. Privacy check BEFORE importing: nothing from the following list may exist on disk, in history, or in logs.
	if hist := h.b.ListHistory(); len(hist) != 0 {
		t.Fatalf("following import browsing wrote recent parse history: %+v", hist)
	}
	allBrowseSentinels := []string{
		dyImportSentinelOwnedName,
		dyImportSentinelNew1Name,
		dyImportSentinelNew1Sign,
		dyImportSentinelNew2Name,
		dyImportSentinelUnselected,
		dyImportSentinelSignedSig,
	}
	scanTreeForStrings(t, h.b.loc.DataDir, allBrowseSentinels)
	scanTreeForStrings(t, h.b.loc.LogsDir, allBrowseSentinels)
	scanTreeForStrings(t, h.b.loc.DefaultCacheDir, allBrowseSentinels)
	logs, _ := h.b.RecentLogs(200)
	joinedLogs := strings.Join(logs, "\n")
	if !strings.Contains(joinedLogs, "following_import.douyin page=1 items=3 more=true") {
		t.Fatalf("expected sanitized metadata log line, got:\n%s", joinedLogs)
	}
	for _, s := range allBrowseSentinels {
		if strings.Contains(joinedLogs, s) {
			t.Fatalf("sentinel %q leaked into recent logs", s)
		}
	}

	// 6. Page-number compatibility API works end-to-end and returns empty on out-of-range page with 0 extra requests.
	p1, err := h.b.FollowingCreatorsPage(ctx, "douyin", "", 1)
	if err != nil || len(p1.Items) != 3 || !p1.HasMore || p1.NextPage != 2 || p1.NextCursor != "1700000000" {
		t.Fatalf("FollowingCreatorsPage(1) = %+v err=%v", p1, err)
	}
	p2, err := h.b.FollowingCreatorsPage(ctx, "douyin", "", 2)
	if err != nil || len(p2.Items) != 1 || p2.HasMore || p2.NextPage != 0 || p2.NextCursor != "" {
		t.Fatalf("FollowingCreatorsPage(2) = %+v err=%v", p2, err)
	}
	reqsBeforeP3 := h.dyReqs.Load()
	p3, err := h.b.FollowingCreatorsPage(ctx, "douyin", "", 3)
	if err != nil || p3.HasMore || len(p3.Items) != 0 || h.dyReqs.Load() != reqsBeforeP3 {
		t.Fatalf("FollowingCreatorsPage(3) = %+v err=%v deltaReqs=%d", p3, err, h.dyReqs.Load()-reqsBeforeP3)
	}

	// 7. Batch import (DEC-080 default full_archive) with 0 extra HTTP calls, skipping already-owned & batch dupes.
	reqsBeforeImport := h.dyReqs.Load()
	imp, err := h.b.ImportFollowingCreators("douyin", []FollowingCreatorDTO{
		fp1.Items[0], // already owned -> skipped
		fp1.Items[1], // created
		fp1.Items[1], // duplicate in batch -> skipped
		fp2.Items[0], // created
	}, subscription.DefaultSubRules())
	if err != nil {
		t.Fatalf("ImportFollowingCreators(douyin): %v", err)
	}
	if imp.Created != 2 || imp.Skipped != 2 {
		t.Fatalf("ImportFollowingCreators result = %+v, want Created=2 Skipped=2", imp)
	}
	if h.dyReqs.Load() != reqsBeforeImport {
		t.Fatalf("ImportFollowingCreators issued %d HTTP requests, want 0", h.dyReqs.Load()-reqsBeforeImport)
	}

	// Verify imported subscriptions keep exact sec_uid (including __), UniqueID, DEC-080 default tags, and strip signed Face URLs.
	owner1, ok1 := h.b.OwnerOfAccount("douyin", dyImportNew1SecUID)
	owner2, ok2 := h.b.OwnerOfAccount("douyin", dyImportNew2SecUID)
	if !ok1 || !ok2 {
		t.Fatalf("imported Douyin accounts not owned: ok1=%v ok2=%v", ok1, ok2)
	}
	if !slices.Equal(owner1.Tags, subscription.DefaultNewSubTags()) || !slices.Equal(owner2.Tags, subscription.DefaultNewSubTags()) {
		t.Fatalf("imported Douyin subs tags = %v / %v, want DEC-080 default %v", owner1.Tags, owner2.Tags, subscription.DefaultNewSubTags())
	}
	if len(owner1.Accounts) != 1 || owner1.Accounts[0].UID != dyImportNew1SecUID || owner1.Accounts[0].UniqueID != "dy_new_1" || owner1.Accounts[0].Face != "" {
		t.Fatalf("imported account 1 = %+v (expected preserved sec_uid & uniqueId and stripped signed face)", owner1.Accounts)
	}
	if len(owner2.Accounts) != 1 || owner2.Accounts[0].UID != dyImportNew2SecUID || owner2.Accounts[0].UniqueID != "889900" {
		t.Fatalf("imported account 2 = %+v", owner2.Accounts)
	}

	// Unselected creator and signed avatar query parameters must NEVER be persisted on disk.
	scanTreeForStrings(t, h.b.loc.DataDir, []string{dyImportSentinelUnselected, dyImportSentinelSignedSig, dyImportSentinelNew1Sign})
	scanTreeForStrings(t, h.b.loc.LogsDir, allBrowseSentinels)

	// Reloading page 1 now marks newly imported creators as Subscribed=true.
	after1, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", "")
	if err != nil {
		t.Fatalf("reload page 1 after import: %v", err)
	}
	if !after1.Items[0].Subscribed || !after1.Items[1].Subscribed || after1.Items[2].Subscribed {
		t.Fatalf("Subscribed flags after import wrong: %+v", after1.Items)
	}
}

func TestDouyinFollowingImportFailurePathsBackoffIsolationAndLogoutCleanup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	h := newDouyinFollowingImportHarness(t)
	h.loginBilibili(t)
	h.loginDouyin(t)

	// 1. Genuine empty list -> 0 items, HasMore=false, no error, no backoff.
	h.dyMode.Store("empty")
	emptyPage, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", "")
	if err != nil || len(emptyPage.Items) != 0 || emptyPage.HasMore || emptyPage.NextCursor != "" {
		t.Fatalf("empty list = %+v err=%v", emptyPage, err)
	}
	if inBackoff, _ := h.b.subs.IsSiteInBackoff("douyin"); inBackoff {
		t.Fatal("empty list must not trigger Douyin backoff")
	}

	// 2. Page 2 null list with has_more=0 -> clean end of pagination.
	h.dyMode.Store("null_last_page")
	nl1, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", "")
	if err != nil || len(nl1.Items) != 1 || !nl1.HasMore {
		t.Fatalf("null_last_page p1 = %+v err=%v", nl1, err)
	}
	nl2, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", nl1.NextCursor)
	if err != nil || len(nl2.Items) != 0 || nl2.HasMore || nl2.NextCursor != "" {
		t.Fatalf("null_last_page p2 = %+v err=%v", nl2, err)
	}

	// 3. Network failure -> ErrKindNetwork, does NOT trigger Douyin backoff.
	h.dyMode.Store("network")
	if _, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", ""); !site.IsKind(err, site.ErrKindNetwork) {
		t.Fatalf("network mode err = %v, want network", err)
	}
	if inBackoff, _ := h.b.subs.IsSiteInBackoff("douyin"); inBackoff {
		t.Fatal("network failure must not trigger Douyin backoff")
	}

	// 4. Risk control (empty shell / captcha) & rate limit (429): isolates ONLY Douyin backoff,
	//    Bilibili remains completely unaffected, and DEC-089 manual probe recovers immediately on 200 OK.
	h.dyMode.Store("shell")
	if _, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", ""); !site.IsKind(err, site.ErrKindRiskControl) {
		t.Fatalf("shell mode err = %v, want risk_control", err)
	}
	if inBackoff, _ := h.b.subs.IsSiteInBackoff("douyin"); !inBackoff {
		t.Fatal("Douyin shell risk_control must activate Douyin backoff")
	}
	if biliBackoff, _ := h.b.subs.IsSiteInBackoff("bilibili"); biliBackoff {
		t.Fatal("Douyin backoff must not leak into Bilibili")
	}
	if _, err := h.b.FollowingCreatorsPage(ctx, "bilibili", "", 1); err != nil {
		t.Fatalf("Bilibili FollowingCreatorsPage must remain unaffected during Douyin backoff: %v", err)
	}

	// Manual probe during active Douyin backoff sends 1 request, preserves BackoffLevel, and wraps error.
	levelBefore := h.b.subs.GetSiteSchedulerState("douyin").BackoffLevel
	reqsBeforeProbe := h.dyReqs.Load()
	h.dyMode.Store("rate_limit")
	_, probeErr := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", "")
	if !site.IsKind(probeErr, site.ErrKindRateLimited) || !strings.Contains(probeErr.Error(), "探测仍处于限流中，已保持退避") {
		t.Fatalf("expected wrapped rate_limited probe error, got %v", probeErr)
	}
	if h.dyReqs.Load() != reqsBeforeProbe+1 {
		t.Fatalf("manual probe sent %d requests, want 1", h.dyReqs.Load()-reqsBeforeProbe)
	}
	if afterLevel := h.b.subs.GetSiteSchedulerState("douyin").BackoffLevel; afterLevel != levelBefore {
		t.Fatalf("manual probe escalated Douyin BackoffLevel from %d to %d", levelBefore, afterLevel)
	}

	// Recovery on next manual probe clears Douyin backoff immediately.
	h.dyMode.Store("")
	if _, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", ""); err != nil {
		t.Fatalf("recovery probe failed: %v", err)
	}
	if inBackoff, _ := h.b.subs.IsSiteInBackoff("douyin"); inBackoff {
		t.Fatal("successful manual probe must clear Douyin backoff immediately")
	}

	// 5. Auth expiry (status_code 2483): returns auth_required, marks Douyin expired, clears Douyin memory caches,
	//    and leaves Bilibili unaffected.
	h.dyMode.Store("auth_expired")
	if _, err := h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", ""); !site.IsKind(err, site.ErrKindAuthRequired) {
		t.Fatalf("auth_expired mode err = %v, want auth_required", err)
	}
	if st := h.b.StatusOf("douyin"); st.LoggedIn || st.State != "expired" {
		t.Fatalf("Douyin status after 2483 = %+v, want expired", st)
	}
	if !h.b.StatusOf("bilibili").LoggedIn {
		t.Fatal("Douyin auth expiry must not affect Bilibili login status")
	}
	h.b.douyinMemMu.Lock()
	seenAfterExp := len(h.b.douyinFollowingSeen)
	curAfterExp := len(h.b.douyinFollowingCursors)
	h.b.douyinMemMu.Unlock()
	if seenAfterExp != 0 || curAfterExp != 0 {
		t.Fatalf("Douyin auth expiry left memory caches non-empty: seen=%d cursors=%d", seenAfterExp, curAfterExp)
	}

	// 6. Re-login, populate following caches, then LogoutSite("douyin") clears all in-memory maps.
	h.dyMode.Store("")
	h.loginDouyin(t)
	if _, err := h.b.FollowingCreatorsPage(ctx, "douyin", "", 1); err != nil {
		t.Fatalf("re-logged page 1 failed: %v", err)
	}
	h.b.douyinMemMu.Lock()
	if len(h.b.douyinFollowingSeen) == 0 || len(h.b.douyinFollowingCursors) == 0 {
		h.b.douyinMemMu.Unlock()
		t.Fatal("expected non-empty Douyin following seen/cursor maps after page 1")
	}
	h.b.douyinMemMu.Unlock()

	if _, err := h.b.LogoutSite("douyin"); err != nil {
		t.Fatalf("LogoutSite(douyin): %v", err)
	}
	h.b.douyinMemMu.Lock()
	seenAfterLogout := len(h.b.douyinFollowingSeen)
	curAfterLogout := len(h.b.douyinFollowingCursors)
	h.b.douyinMemMu.Unlock()
	if seenAfterLogout != 0 || curAfterLogout != 0 {
		t.Fatalf("LogoutSite(douyin) left memory caches non-empty: seen=%d cursors=%d", seenAfterLogout, curAfterLogout)
	}

	// 7. Concurrent access across FollowingCreatorsPageWithCursor and clearDouyinMemoryCaches must not race.
	h.loginDouyin(t)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				_, _ = h.b.FollowingCreatorsPageWithCursor(ctx, "douyin", "", "")
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for j := 0; j < 5; j++ {
			h.b.clearDouyinMemoryCaches()
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()
}
