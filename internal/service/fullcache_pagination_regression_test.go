package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/credential"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/subscription"
)

func TestBackendHonorsOptionsFullCacheUseFeatureOriginal(t *testing.T) {
	t.Parallel()
	bDefault, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend default: %v", err)
	}
	defer bDefault.Close()
	if bDefault.weiboFullCacheUseFeatureOriginal() {
		t.Fatal("default fullCacheUseFeatureOriginal must be false (feature=0)")
	}

	bOptIn, err := NewBackend(Options{
		Locations:                   testLocations(t),
		Desktop:                     NewMockDesktop(),
		DisableBgWorkers:            true,
		FullCacheUseFeatureOriginal: true,
	})
	if err != nil {
		t.Fatalf("NewBackend opt-in: %v", err)
	}
	defer bOptIn.Close()
	if !bOptIn.weiboFullCacheUseFeatureOriginal() {
		t.Fatal("Options.FullCacheUseFeatureOriginal=true was ignored by NewBackend")
	}
}

// TestWeiboFullCacheMultiPagePeriodicManualDEC096CursorSafetyAndBottomTipsText verifies:
//  1. Periodic 3-page full-cache (>40 items) walks all pages via feature=0 + since_id,
//     caches all originals, skips uncached retweets/fast-retweets, and inspects already-cached forwards (DEC-096).
//  2. Manual UI Page 1 (feature=0) + API Page 2 + API Page 3 caches >40 items with zero dropped originals
//     across the Page 1 -> Page 2 boundary and zero redundant Page 1 API refetch.
//  3. Explicit SetWeiboFullCacheUseFeatureOriginal(true) never passes an incompatible feature=0 UI cursor
//     into a feature=1 pager: restarts cleanly at page=1 with empty since_id and deduplicates via seenKeys
//     so originals between UI Page 1 and API Page 2 are never dropped.
//  4. Non-empty page with bottom_tips_visible=false and non-empty bottom_tips_text terminates cleanly and records Note.
func TestWeiboFullCacheMultiPagePeriodicManualDEC096CursorSafetyAndBottomTipsText(t *testing.T) {
	t.Parallel()

	const (
		uid       = "5200000001"
		selfUID   = "5200000099"
		ownerName = "合成多页博主"
	)

	makeOrig := func(idx int) string {
		mid := fmt.Sprintf("520000000000%04d", idx)
		return fmt.Sprintf(`{"idstr":%q,"mid":%q,"mblogid":"Qorig%04d","created_at":"Sat Nov 21 15:00:%02d +0800 2026","text_raw":"原创微博 #%d","text":"原创微博 #%d","user":{"idstr":%q,"screen_name":%q,"statuses_count":45}}`,
			mid, mid, idx, idx%60, idx, idx, uid, ownerName)
	}
	makeRetweet := func(idx int, linkText string) string {
		mid := fmt.Sprintf("520000000099%04d", idx)
		oriMid := fmt.Sprintf("510000000099%04d", idx)
		return fmt.Sprintf(`{"idstr":%q,"mid":%q,"mblogid":"Qrt%04d","created_at":"Sat Nov 21 14:00:%02d +0800 2026","text_raw":%q,"text":%q,"user":{"idstr":%q,"screen_name":%q,"statuses_count":45},"retweeted_status":{"idstr":%q,"mid":%q,"mblogid":"Qori%04d","created_at":"Sat Nov 21 13:00:00 +0800 2026","text_raw":"原博内容 #%d","text":"原博内容 #%d","user":{"idstr":"5200000088","screen_name":"原博主"}}}`,
			mid, mid, idx, idx%60, linkText, linkText, uid, ownerName, oriMid, oriMid, idx, idx, idx)
	}
	makeFastRetweet := func(idx int) string {
		mid := fmt.Sprintf("520000000088%04d", idx)
		return fmt.Sprintf(`{"idstr":%q,"mid":%q,"mblogid":"Qfrt%04d","ori_mid":"5100000000880001","created_at":"Sat Nov 21 12:00:00 +0800 2026","text_raw":"快转微博 #%d","text":"快转微博 #%d","user":{"idstr":"5200000088","screen_name":"原博主"}}`,
			mid, mid, idx, idx, idx)
	}

	// Build 3 realistic feature=0 pages totaling 45 items:
	// - Page 1 (15 items): originals 1..12, uncached retweets 1..2, cached forward 99 (DEC-096)
	// - Page 2 (15 items): originals 13..24, uncached retweets 3..4, fast-retweet 1
	// - Page 3 (15 items): originals 25..36, uncached retweets 5..6, fast-retweet 2
	// Total = 45 items (36 originals + 6 uncached retweets + 2 uncached fast-retweets + 1 already-cached forward).
	cachedFwdMid := fmt.Sprintf("520000000099%04d", 99)
	page1Items := make([]string, 0, 15)
	for i := 1; i <= 12; i++ {
		page1Items = append(page1Items, makeOrig(i))
	}
	page1Items = append(page1Items, makeRetweet(1, "未缓存转发 1"), makeRetweet(2, "未缓存转发 2"), makeRetweet(99, "已缓存转发升级正文"))

	page2Items := make([]string, 0, 15)
	for i := 13; i <= 24; i++ {
		page2Items = append(page2Items, makeOrig(i))
	}
	page2Items = append(page2Items, makeRetweet(3, "未缓存转发 3"), makeRetweet(4, "未缓存转发 4"), makeFastRetweet(1))

	page3Items := make([]string, 0, 15)
	for i := 25; i <= 36; i++ {
		page3Items = append(page3Items, makeOrig(i))
	}
	page3Items = append(page3Items, makeRetweet(5, "未缓存转发 5"), makeRetweet(6, "未缓存转发 6"), makeFastRetweet(2))

	newMultiPageBackend := func(t *testing.T, handler http.HandlerFunc) (*Backend, context.CancelFunc) {
		t.Helper()
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		b, err := NewBackend(Options{
			Locations: testLocations(t),
			WeiboOpts: weibo.ClientOptions{
				AllowLocalhost: true,
				MinInterval:    -1,
				JitterMax:      -1,
				Endpoints: weibo.Endpoints{
					PCBasicInfo:     srv.URL + "/ajax/setting/getBasicInfo",
					ProfileInfo:     srv.URL + "/ajax/profile/info",
					StatusesMyMblog: srv.URL + "/ajax/statuses/mymblog",
					StatusesShow:    srv.URL + "/ajax/statuses/show",
				},
			},
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueuePacing: fastTestQueuePacing(),
		})
		if err != nil {
			t.Fatalf("NewBackend: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })
		runCtx, cancelRun := context.WithCancel(context.Background())
		if err := b.dl.Start(runCtx); err != nil {
			cancelRun()
			t.Fatalf("dl.Start: %v", err)
		}
		b.queue.Start(runCtx)
		t.Cleanup(cancelRun)
		if _, err := b.LoginWithCookie(context.Background(), "weibo", synthWeiboCookie(), ""); err != nil {
			t.Fatalf("LoginWithCookie: %v", err)
		}
		return b, cancelRun
	}

	baseHandler := func(myMblogFn func(w http.ResponseWriter, r *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/ajax/setting/getBasicInfo":
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"screen_name":"合成自检账号","domain":"synthselfmp"}}`)
			case "/ajax/profile/info":
				if r.URL.Query().Get("screen_name") == "合成自检账号" || r.URL.Query().Get("uid") == selfUID {
					_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"user":{"idstr":%q,"screen_name":"合成自检账号","statuses_count":1}}}`, selfUID)
					return
				}
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"user":{"idstr":%q,"screen_name":%q,"statuses_count":45}}}`, uid, ownerName)
			case "/ajax/statuses/mymblog":
				myMblogFn(w, r)
			default:
				http.NotFound(w, r)
			}
		}
	}

	t.Run("periodic_3_pages_gt40_items_with_dec096_cached_forward", func(t *testing.T) {
		var mu sync.Mutex
		var reqLog []string
		b, _ := newMultiPageBackend(t, baseHandler(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			page, feat, since := q.Get("page"), q.Get("feature"), q.Get("since_id")
			mu.Lock()
			reqLog = append(reqLog, fmt.Sprintf("page=%s&feature=%s&since_id=%s", page, feat, since))
			mu.Unlock()
			if feat == "1" {
				// Simulate live Weibo PC mymblog?feature=1 omitting since_id!
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"","total":45,"list":[%s]}}`, strings.Join(page1Items[:12], ","))
				return
			}
			switch {
			case page == "1" && since == "":
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"since_p2","total":45,"list":[%s]}}`, strings.Join(page1Items, ","))
			case page == "2" && since == "since_p2":
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"since_p3","total":45,"list":[%s]}}`, strings.Join(page2Items, ","))
			case page == "3" && since == "since_p3":
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"","total":45,"list":[%s]}}`, strings.Join(page3Items, ","))
			default:
				_, _ = w.Write([]byte(`{"ok":1,"data":{"since_id":"","total":45,"list":[]}}`))
			}
		}))

		// Seed an already-cached forward at CacheStandardVersion=1 so DEC-096 inspection upgrades its metadata to current standard!
		fwdDir := filepath.Join(b.loc.DefaultCacheDir, "weibo", uid+"_"+ownerName, "forwards", cachedFwdMid)
		if err := os.MkdirAll(fwdDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := b.LibraryStore().SaveItem(fwdDir, library.ItemMetadata{
			ID:                   cachedFwdMid,
			Site:                 "weibo",
			Kind:                 "dynamic",
			DynamicType:          "forward",
			Title:                "已缓存转发升级正文",
			Text:                 "已缓存转发升级正文",
			Author:               library.ItemAuthor{UID: uid, Name: ownerName},
			Via:                  &library.ItemVia{Reason: "forward", Site: "weibo", UID: uid, Name: ownerName},
			Origin:               &library.ItemOrigin{ID: fmt.Sprintf("510000000099%04d", 99), Text: "原博内容 #99", Author: library.ItemAuthor{UID: "5200000088", Name: "原博主"}},
			Status:               "complete",
			CacheStandardVersion: 1,
		}); err != nil {
			t.Fatalf("SaveItem cached forward: %v", err)
		}

		ctx := context.Background()
		sub, err := b.CreateSubscription("多页定期订阅", "", []subscription.AccountRef{{Site: "weibo", UID: uid, Name: ownerName}}, subscription.DefaultSubRules())
		if err != nil {
			t.Fatalf("CreateSubscription: %v", err)
		}
		if _, err := b.SetSubscriptionTags(sub.ID, []string{subscription.TagFullCache}); err != nil {
			t.Fatalf("SetSubscriptionTags: %v", err)
		}
		started := b.startDueFullCacheSweeps(ctx, time.Now())
		if len(started) != 1 {
			t.Fatalf("startDueFullCacheSweeps = %v, want 1", started)
		}
		done := waitQueueTerminal(t, b, started[0])
		if done.Status != CacheQueueCompleted {
			t.Fatalf("periodic sweep ended with status=%s stop=%s", done.Status, done.StopReason)
		}
		// All 36 originals across all 3 pages must be cached complete.
		for i := 1; i <= 36; i++ {
			key := fmt.Sprintf("weibo:dynamic:520000000000%04d", i)
			it, ok, err := b.LibraryStore().GetItem(key)
			if err != nil || !ok || it.Status != "complete" {
				t.Fatalf("original #%d (%s) not cached complete: ok=%v status=%q err=%v", i, key, ok, it.Status, err)
			}
		}
		// Uncached retweets/fast-retweets must stay skipped.
		for i := 1; i <= 6; i++ {
			key := fmt.Sprintf("weibo:dynamic:520000000099%04d", i)
			if _, ok, _ := b.LibraryStore().GetItem(key); ok {
				t.Fatalf("uncached retweet %s must be skipped", key)
			}
		}
		for i := 1; i <= 2; i++ {
			key := fmt.Sprintf("weibo:dynamic:520000000088%04d", i)
			if _, ok, _ := b.LibraryStore().GetItem(key); ok {
				t.Fatalf("uncached fast-retweet %s must be skipped", key)
			}
		}
		// Already-cached forward must have been inspected by DEC-096 (stamped to WeiboCacheStandardVersion).
		fwdMeta, ok, err := b.LibraryStore().GetItem("weibo:dynamic:" + cachedFwdMid)
		if err != nil || !ok || fwdMeta.CacheStandardVersion < library.WeiboCacheStandardVersion {
			t.Fatalf("expected DEC-096 inspection to upgrade cached forward standard version, got ok=%v ver=%d err=%v", ok, fwdMeta.CacheStandardVersion, err)
		}
		mu.Lock()
		gotLog := append([]string(nil), reqLog...)
		mu.Unlock()
		wantLog := []string{"page=1&feature=0&since_id=", "page=2&feature=0&since_id=since_p2", "page=3&feature=0&since_id=since_p3"}
		if strings.Join(gotLog, "|") != strings.Join(wantLog, "|") {
			t.Fatalf("mymblog sequence = %v, want %v", gotLog, wantLog)
		}
	})

	t.Run("manual_ui_page1_plus_api_page2_and_page3_gt40_items", func(t *testing.T) {
		var mu sync.Mutex
		var reqLog []string
		b, _ := newMultiPageBackend(t, baseHandler(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			page, feat, since := q.Get("page"), q.Get("feature"), q.Get("since_id")
			mu.Lock()
			reqLog = append(reqLog, fmt.Sprintf("page=%s&feature=%s&since_id=%s", page, feat, since))
			mu.Unlock()
			switch {
			case page == "1" && since == "":
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"since_p2","total":45,"list":[%s]}}`, strings.Join(page1Items, ","))
			case page == "2" && since == "since_p2":
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"since_p3","total":45,"list":[%s]}}`, strings.Join(page2Items, ","))
			case page == "3" && since == "since_p3":
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"","total":45,"list":[%s]}}`, strings.Join(page3Items, ","))
			default:
				_, _ = w.Write([]byte(`{"ok":1,"data":{"since_id":"","total":45,"list":[]}}`))
			}
		}))

		ctx := context.Background()
		uiPage1, err := b.WeiboUserPosts(ctx, uid, "")
		if err != nil || !uiPage1.HasMore || uiPage1.NextCursor != "2:since_p2" {
			t.Fatalf("WeiboUserPosts page 1 = (%+v, %v)", uiPage1, err)
		}
		task, err := b.EnqueueCacheQueue(ctx, CacheQueueRequest{
			Site:       "weibo",
			List:       "posts",
			User:       uid,
			UserName:   ownerName,
			WeiboPosts: uiPage1.Posts,
			Cursor:     uiPage1.NextCursor,
			HasMore:    uiPage1.HasMore,
		})
		if err != nil {
			t.Fatalf("EnqueueCacheQueue: %v", err)
		}
		done := waitQueueTerminal(t, b, task.ID)
		if done.Status != CacheQueueCompleted {
			t.Fatalf("manual full-cache status=%s stop=%s", done.Status, done.StopReason)
		}
		for i := 1; i <= 36; i++ {
			key := fmt.Sprintf("weibo:dynamic:520000000000%04d", i)
			if it, ok, err := b.LibraryStore().GetItem(key); err != nil || !ok || it.Status != "complete" {
				t.Fatalf("original #%d missing across UI->API boundary: ok=%v status=%q err=%v", i, ok, it.Status, err)
			}
		}
		mu.Lock()
		gotLog := append([]string(nil), reqLog...)
		mu.Unlock()
		// Page 1 fetched once by UI, then queue fetched only Page 2 and Page 3 (0 redundant Page 1).
		wantLog := []string{"page=1&feature=0&since_id=", "page=2&feature=0&since_id=since_p2", "page=3&feature=0&since_id=since_p3"}
		if strings.Join(gotLog, "|") != strings.Join(wantLog, "|") {
			t.Fatalf("manual UI+queue mymblog sequence = %v, want %v", gotLog, wantLog)
		}
	})

	t.Run("explicit_feature_original_true_discards_incompatible_ui_cursor_without_dropping_originals", func(t *testing.T) {
		var mu sync.Mutex
		var feat1Calls []string
		b, _ := newMultiPageBackend(t, baseHandler(func(w http.ResponseWriter, r *http.Request) {
			q := r.URL.Query()
			page, feat, since := q.Get("page"), q.Get("feature"), q.Get("since_id")
			if feat == "1" {
				mu.Lock()
				feat1Calls = append(feat1Calls, fmt.Sprintf("page=%s&since_id=%s", page, since))
				mu.Unlock()
				if page == "1" {
					// Originals #1..#2 (already on UI Page 1) plus #3..#4 (intermediate originals that
					// would have been silently skipped if the feature=0 "2:since_f0" cursor were reused).
					items := []string{makeOrig(1), makeOrig(2), makeOrig(3), makeOrig(4)}
					_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"","total":4,"list":[%s]}}`, strings.Join(items, ","))
					return
				}
				// Page 2 would only have older originals (#5), skipping #3..#4!
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"","total":4,"list":[%s]}}`, makeOrig(5))
				return
			}
			// UI Page 1 (feature=0): 2 originals + 3 retweets, returns feature=0 cursor "since_f0".
			items := []string{makeOrig(1), makeRetweet(1, "转发1"), makeRetweet(2, "转发2"), makeRetweet(3, "转发3"), makeOrig(2)}
			_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"since_f0","total":5,"list":[%s]}}`, strings.Join(items, ","))
		}))

		ctx := context.Background()
		uiPage1, err := b.WeiboUserPosts(ctx, uid, "")
		if err != nil || uiPage1.NextCursor != "2:since_f0" || !uiPage1.HasMore {
			t.Fatalf("UI page 1 = (%+v, %v)", uiPage1, err)
		}

		// Explicitly opt into feature=1 before enqueuing manual UI cache-all.
		b.SetWeiboFullCacheUseFeatureOriginal(true)
		task, err := b.EnqueueCacheQueue(ctx, CacheQueueRequest{
			Site:       "weibo",
			List:       "posts",
			User:       uid,
			UserName:   ownerName,
			WeiboPosts: uiPage1.Posts,
			Cursor:     uiPage1.NextCursor,
			HasMore:    uiPage1.HasMore,
		})
		if err != nil {
			t.Fatalf("EnqueueCacheQueue(feature=1): %v", err)
		}
		done := waitQueueTerminal(t, b, task.ID)
		if done.Status != CacheQueueCompleted {
			t.Fatalf("feature=1 queue status=%s stop=%s", done.Status, done.StopReason)
		}
		mu.Lock()
		gotFeat1 := append([]string(nil), feat1Calls...)
		mu.Unlock()
		if len(gotFeat1) != 1 || gotFeat1[0] != "page=1&since_id=" {
			t.Fatalf("feature=1 pager must restart at page=1 with empty since_id, got calls=%v", gotFeat1)
		}
		for i := 1; i <= 4; i++ {
			key := fmt.Sprintf("weibo:dynamic:520000000000%04d", i)
			if it, ok, err := b.LibraryStore().GetItem(key); err != nil || !ok || it.Status != "complete" {
				t.Fatalf("original #%d (%s) was dropped: ok=%v status=%q err=%v", i, key, ok, it.Status, err)
			}
		}
		if done.CachedCount != 4 {
			t.Fatalf("CachedCount = %d, want 4 (UI Page 1 originals deduplicated via seenKeys)", done.CachedCount)
		}
	})

	t.Run("non_empty_bottom_tips_text_without_visible_flag_advances_with_since_id_and_stops_at_eof", func(t *testing.T) {
		var pageCalls atomic.Int32
		b, _ := newMultiPageBackend(t, baseHandler(func(w http.ResponseWriter, r *http.Request) {
			n := pageCalls.Add(1)
			if n == 1 {
				// Intermediate page: bottom_tips_visible=false with non-empty static bottom_tips_text
				// AND non-empty since_id must NOT truncate!
				_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"since_p2_bt","total":45,"bottom_tips_visible":false,"bottom_tips_text":"博主设置了仅展示半年内的微博","list":[%s]}}`, makeOrig(1))
				return
			}
			// Final page: bottom_tips_visible=false, empty since_id, and non-empty bottom_tips_text
			// must stop cleanly and record the visibility note.
			_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"","total":45,"bottom_tips_visible":false,"bottom_tips_text":"博主设置了仅展示半年内的微博","list":[%s]}}`, makeOrig(2))
		}))

		task, err := b.EnqueueCacheQueue(context.Background(), CacheQueueRequest{
			Site:     "weibo",
			List:     "posts",
			User:     uid,
			UserName: ownerName,
		})
		if err != nil {
			t.Fatalf("EnqueueCacheQueue: %v", err)
		}
		done := waitQueueTerminal(t, b, task.ID)
		if done.Status != CacheQueueCompleted {
			t.Fatalf("status=%s stop=%s", done.Status, done.StopReason)
		}
		if !strings.Contains(done.Note, "半年") {
			t.Fatalf("expected bottom_tips_text in Note on final page, got %q", done.Note)
		}
		if got := pageCalls.Load(); got != 2 {
			t.Fatalf("expected 2 mymblog requests (page 1 advanced, page 2 ended at empty since_id), got %d", got)
		}
		for i := 1; i <= 2; i++ {
			key := fmt.Sprintf("weibo:dynamic:520000000000%04d", i)
			if it, ok, err := b.LibraryStore().GetItem(key); err != nil || !ok || it.Status != "complete" {
				t.Fatalf("original #%d missing: ok=%v status=%q err=%v", i, ok, it.Status, err)
			}
		}
	})
}

func TestXQueueCursorSanitizerPreservesBase64AndRejectsSecrets(t *testing.T) {
	t.Parallel()

	valid := []string{
		"DAAHCgAB/+SynthCursor99==",
		"DAAHCgAB/sub==",
		"DAAHCgAB-sid=",
		"DAAHCgAB+ct0=",
		"DAAHCgAB+alf=",
		"DAAHCgAB+kdt=",
		"DAAHCgAB/kid==",
		"DAAHCgAB/scf=",
		"DAAHCgAB/alc==",
		"DAAHCgAB/sub==|1800000000000000001",
		"DAAHCgAB-sid=|HBa123+ct0=",
		"CURSOR_PAGE_2",
		"CUR_FOL_PAGE2==",
	}
	for _, c := range valid {
		if got := sanitizeQueueCursorForSite(site.X, c); got != c {
			t.Errorf("sanitizeQueueCursorForSite(X, %q) = %q, want preserved", c, got)
		}
	}

	rejected := []string{
		"",
		"   ",
		"auth_token=SECRET",
		"ct0=abcdef123456",
		"kdt=secret_value",
		"sub=real_cookie_value",
		"sid=session123",
		"https://evil.example/?auth_token=LEAK",
		"http://evil.example/path",
		"Cookie: auth_token=SECRET; ct0=CSRF",
		"Bearer eyJhbGciOiJIUzI1NiJ9",
		"trace-remote:secret_token",
		"auth_token=",
		"ct0=",
		"sub==",
		"sid=",
		"DAAHCgAB/+abc|auth_token=SECRET",
		"DAAHCgAB/+abc|ct0=",
		"cursor with whitespace",
		"\"DAAHCgAB/sub==\"",
		"'DAAHCgAB/sub=='",
		"foo=bar",
		"DAAHCgAB===",
		"|DAAHCgAB==",
		"DAAHCgAB==|",
		"auth_token%3DSECRET",
		strings.Repeat("A", 513),
	}
	for _, c := range rejected {
		if got := sanitizeQueueCursorForSite(site.X, c); got != "" {
			t.Errorf("sanitizeQueueCursorForSite(X, %q) = %q, want empty (rejected)", c, got)
		}
	}
}

// TestCacheQueueNonEmptyPageCursorGuardsAndEmptyPageCap verifies:
//   - Non-empty page returning hasMore=true with nextCursor==prevCursor terminates cleanly (both enqueued & all-skipped paths).
//   - Non-empty page returning hasMore=true with sanitizer-rejected cursor terminates cleanly without resetting to page 1.
//   - Consecutive empty pages with advancing cursors stop cleanly at maxConsecutiveEmptyQueuePages instead of looping forever.
func TestCacheQueueNonEmptyPageCursorGuardsAndEmptyPageCap(t *testing.T) {
	t.Parallel()

	newQueueBackend := func(t *testing.T) *Backend {
		t.Helper()
		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueuePacing: fastTestQueuePacing(),
		})
		if err != nil {
			t.Fatalf("NewBackend: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })
		seedBiliLogin(t, b)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		b.queue.Start(ctx)
		return b
	}

	t.Run("stalled_cursor_enqueued_and_all_skipped", func(t *testing.T) {
		b := newQueueBackend(t)

		// Case 1: Page 1 enqueues item and advances to "cur_1"; Page 2 enqueues item and repeats "cur_1".
		var callsEnq atomic.Int32
		t1, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "51001", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "51001", UserName: "UP1",
		}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			n := callsEnq.Add(1)
			if n > 5 {
				return nil, "", false, nil
			}
			key := fmt.Sprintf("bilibili:dynamic:51001%d", n)
			return []queueCandidate{{
				key:   key,
				title: "item",
				enqueue: func(context.Context) (queueEnqueued, error) {
					return queueEnqueued{itemKey: key, title: "item"}, nil
				},
			}}, "cur_1", true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		done1 := waitQueueTerminal(t, b, t1.ID)
		if done1.Status != CacheQueueCompleted || callsEnq.Load() != 2 || done1.CachedCount != 2 {
			t.Fatalf("stalled enqueued page: status=%s calls=%d cached=%d", done1.Status, callsEnq.Load(), done1.CachedCount)
		}

		// Case 2: All-skipped non-empty page repeats "cur_skip" (hits :1730 skipped-page path).
		var callsSkip atomic.Int32
		t2, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "51002", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "51002", UserName: "UP2",
		}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			n := callsSkip.Add(1)
			if n > 5 {
				return nil, "", false, nil
			}
			return []queueCandidate{{
				key:         fmt.Sprintf("bilibili:dynamic:51002%d", n),
				title:       "skipped",
				uncacheable: true,
			}}, "cur_skip", true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		done2 := waitQueueTerminal(t, b, t2.ID)
		if done2.Status != CacheQueueCompleted || callsSkip.Load() != 2 {
			t.Fatalf("stalled all-skipped page: status=%s calls=%d", done2.Status, callsSkip.Load())
		}
	})

	t.Run("sanitizer_rejected_cursor_never_resets_to_page1", func(t *testing.T) {
		b := newQueueBackend(t)

		// Case 1: Enqueued page returns unsafe cursor with hasMore=true -> must stop after 1 call, NOT reset to page 1.
		var callsEnq atomic.Int32
		t1, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "52001", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "52001", UserName: "UP1",
		}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			n := callsEnq.Add(1)
			if n > 5 {
				return nil, "", false, nil
			}
			key := fmt.Sprintf("bilibili:dynamic:52001%d", n)
			return []queueCandidate{{
				key:   key,
				title: "item",
				enqueue: func(context.Context) (queueEnqueued, error) {
					return queueEnqueued{itemKey: key, title: "item"}, nil
				},
			}}, "https://evil.example/?auth_token=SECRET_REJECTED", true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		done1 := waitQueueTerminal(t, b, t1.ID)
		if done1.Status != CacheQueueCompleted || callsEnq.Load() != 1 || done1.Cursor != "" {
			t.Fatalf("rejected cursor enqueued page: status=%s calls=%d cursor=%q", done1.Status, callsEnq.Load(), done1.Cursor)
		}

		// Case 2: All-skipped page returns unsafe cursor with hasMore=true -> must stop after 1 call, NOT loop.
		var callsSkip atomic.Int32
		t2, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "52002", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "52002", UserName: "UP2",
		}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			n := callsSkip.Add(1)
			if n > 5 {
				return nil, "", false, nil
			}
			return []queueCandidate{{
				key:         fmt.Sprintf("bilibili:dynamic:52002%d", n),
				title:       "skipped",
				uncacheable: true,
			}}, "https://evil.example/?auth_token=SECRET_REJECTED", true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		done2 := waitQueueTerminal(t, b, t2.ID)
		if done2.Status != CacheQueueCompleted || callsSkip.Load() != 1 || done2.Cursor != "" {
			t.Fatalf("rejected cursor all-skipped page: status=%s calls=%d cursor=%q", done2.Status, callsSkip.Load(), done2.Cursor)
		}
		raw, err := os.ReadFile(filepath.Join(b.loc.DataDir, cacheQueueFileName))
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(raw, []byte("SECRET_REJECTED")) {
			t.Fatalf("cache-queue.json leaked rejected cursor secret: %s", raw)
		}
	})

	t.Run("consecutive_empty_pages_bounded_by_cap", func(t *testing.T) {
		b := newQueueBackend(t)
		var calls atomic.Int32
		task, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "53001", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "53001", UserName: "UPCap",
		}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			n := calls.Add(1)
			if n > int32(maxConsecutiveEmptyQueuePages+10) {
				return nil, "", false, nil
			}
			return nil, fmt.Sprintf("empty_cur_%d", n), true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		done := waitQueueTerminal(t, b, task.ID)
		if done.Status != CacheQueueCompleted {
			t.Fatalf("empty page cap status=%s stop=%s", done.Status, done.StopReason)
		}
		wantCalls := int32(maxConsecutiveEmptyQueuePages + 1)
		if got := calls.Load(); got != wantCalls {
			t.Fatalf("empty page calls = %d, want %d (cap=%d)", got, wantCalls, maxConsecutiveEmptyQueuePages)
		}
		if done.Note == "" {
			t.Fatal("expected completion Note when stopping at consecutive empty page cap")
		}

		// Contrast: if page 21 (maxConsecutiveEmptyQueuePages + 1) is a genuine EOF (!nextMore),
		// it must record clean completion without the empty_page_cap note.
		var eofCalls atomic.Int32
		eofTask, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "53002", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "53002", UserName: "UPEOF",
		}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			n := eofCalls.Add(1)
			if n <= int32(maxConsecutiveEmptyQueuePages) {
				return nil, fmt.Sprintf("eof_cur_%d", n), true, nil
			}
			return nil, "", false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		eofDone := waitQueueTerminal(t, b, eofTask.ID)
		if eofDone.Status != CacheQueueCompleted || eofCalls.Load() != wantCalls {
			t.Fatalf("exact-21st-page EOF status=%s calls=%d, want completed/%d", eofDone.Status, eofCalls.Load(), wantCalls)
		}
		if eofDone.Note != "" {
			t.Fatalf("exact-21st-page genuine EOF must not set cap Note, got %q", eofDone.Note)
		}
	})
}

// TestXFullCacheAdvancesPastFilteredEmptyPageWithBase64Cursors verifies end-to-end that:
//   - Page 1 returns an original + Base64 cursor ending in "/sub=="
//   - Page 2 returns only replies (rawTweetCount > 0, len(posts) == 0) + Base64 cursor ending in "+ct0="
//   - Page 3 returns an older original + empty cursor
//
// The queue must preserve both Base64 cursors, advance past Page 2 instead of truncating, and cache both originals.
func TestXFullCacheAdvancesPastFilteredEmptyPageWithBase64Cursors(t *testing.T) {
	t.Parallel()
	const (
		orig1ID  = "1791257321273791001"
		reply1ID = "1791257321273791002"
		reply2ID = "1791257321273791003"
		orig3ID  = "1791257321273791004"
		curPage2 = "DAAHCgAB/sub=="
		curPage3 = "DAAHCgAB+ct0="
	)

	h := newXServiceTestHarness(t, func(opts *Options) {
		opts.DisableBgWorkers = false
		opts.CacheQueuePacing = fastTestQueuePacing()
	})
	h.loginX(t)
	ctx := context.Background()

	makeTweet := func(id, replyTo, text string) string {
		return fmt.Sprintf(`{"__typename":"Tweet","rest_id":%q,"core":{"user_results":{"result":%s}},"legacy":{"id_str":%q,"user_id_str":%q,"created_at":"Fri May 17 00:10:00 +0000 2024","in_reply_to_status_id_str":%q,"full_text":%q}}`,
			id,
			synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, h.xSrv.URL+"/xcdn/creator_avatar.png", "Bio", 200),
			id, synthXCreatorRestID, replyTo, text,
		)
	}

	var pagesHit atomic.Int32
	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/"+x.OpUserTweets) {
			return false
		}
		pagesHit.Add(1)
		vars := r.URL.Query().Get("variables")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(vars, curPage3):
			entries := synthXTweetEntry("tweet-"+orig3ID, makeTweet(orig3ID, "", "Page 3 older original post"))
			_, _ = w.Write([]byte(synthXUserTimelineEnvelope(entries)))
		case strings.Contains(vars, curPage2):
			entries := strings.Join([]string{
				synthXTweetEntry("tweet-"+reply1ID, makeTweet(reply1ID, "1791257321273700001", "Reply 1")),
				synthXTweetEntry("tweet-"+reply2ID, makeTweet(reply2ID, "1791257321273700002", "Reply 2")),
				synthXCursorEntry("cursor-bottom-2", "Bottom", curPage3),
			}, ",")
			_, _ = w.Write([]byte(synthXUserTimelineEnvelope(entries)))
		default:
			entries := strings.Join([]string{
				synthXTweetEntry("tweet-"+orig1ID, makeTweet(orig1ID, "", "Page 1 original post")),
				synthXCursorEntry("cursor-bottom-1", "Bottom", curPage2),
			}, ",")
			_, _ = w.Write([]byte(synthXUserTimelineEnvelope(entries)))
		}
		return true
	}
	h.mu.Unlock()

	task, err := h.backend.EnqueueCacheQueue(ctx, CacheQueueRequest{
		Site:     "x",
		List:     "posts",
		User:     synthXCreatorRestID,
		UserName: synthXCreatorName,
	})
	if err != nil {
		t.Fatalf("EnqueueCacheQueue(x): %v", err)
	}
	done := waitQueueTerminal(t, h.backend, task.ID)
	if done.Status != CacheQueueCompleted {
		t.Fatalf("X queue ended with status=%s stop=%s note=%s", done.Status, done.StopReason, done.Note)
	}
	if pagesHit.Load() != 3 {
		t.Fatalf("UserTweets pages fetched = %d, want 3", pagesHit.Load())
	}
	for _, id := range []string{orig1ID, orig3ID} {
		it, ok, err := h.backend.LibraryStore().GetItem("x:dynamic:" + id)
		if err != nil || !ok || it.Status != "complete" {
			t.Fatalf("expected X original %s cached complete, got ok=%v status=%q err=%v", id, ok, it.Status, err)
		}
	}
	if strings.Contains(done.Note, x.VisibleTimelineLimitText) {
		t.Fatalf("filtered-empty page 2 must not produce false visible-limit note: %q", done.Note)
	}
}

// TestDouyinFullCacheRow4EmptyFollowupAndSecondEmptyRiskControl verifies douyin.md §9.2 row 4:
//   - DouyinUserWorks propagates EmptyFollowupSuggested=true.
//   - 1 consecutive Row 4 empty page (aweme_list:[], has_more:1, advancing max_cursor) advances to page 3
//     and caches both page 1 and page 3 works without triggering risk_control.
//   - 2 consecutive empty pages (whether 2nd has has_more:1 or has_more:0) escalate to ErrKindRiskControl (waiting_backoff).
func TestDouyinFullCacheRow4EmptyFollowupAndSecondEmptyRiskControl(t *testing.T) {
	t.Parallel()

	const (
		secUID = "MS4wLjABAAAA_synth_row4_01"
		work1  = "7400000000000004101"
		work3  = "7400000000000004103"
	)
	pngBytes := makeSynthPNGBytes(t)

	makeNoteNode := func(srvURL, id, desc string) string {
		return fmt.Sprintf(`{"aweme_id":%q,"aweme_type":68,"desc":%q,"create_time":1720000000,"author":{"uid":"88001","sec_uid":%q,"nickname":"抖音测试作者"},"images":[{"uri":"tos/p1","width":8,"height":8,"url_list":[%q]}]}`,
			id, desc, secUID, srvURL+"/obj/"+id+".png")
	}

	newDouyinTestBackend := func(t *testing.T, postHandler func(srvURL string, w http.ResponseWriter, r *http.Request)) *Backend {
		t.Helper()
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/obj/") {
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(pngBytes)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			postHandler(srv.URL, w, r)
		}))
		t.Cleanup(srv.Close)

		b, err := NewBackend(Options{
			Locations: testLocations(t),
			DouyinOpts: douyin.ClientOptions{
				AllowLocalhost: true,
				MinInterval:    -1,
				JitterMax:      -1,
				Endpoints: douyin.Endpoints{
					AwemePost: srv.URL + "/aweme/post",
				},
			},
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueuePacing: fastTestQueuePacing(),
		})
		if err != nil {
			t.Fatalf("NewBackend: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })
		seedDouyinLogin(t, b)
		runCtx, cancelRun := context.WithCancel(context.Background())
		if err := b.dl.Start(runCtx); err != nil {
			cancelRun()
			t.Fatalf("dl.Start: %v", err)
		}
		b.queue.Start(runCtx)
		t.Cleanup(cancelRun)
		return b
	}

	t.Run("single_row4_empty_advances_and_caches_page1_and_page3", func(t *testing.T) {
		var pageReqs atomic.Int32
		b := newDouyinTestBackend(t, func(srvURL string, w http.ResponseWriter, r *http.Request) {
			cur := r.URL.Query().Get("max_cursor")
			pageReqs.Add(1)
			switch cur {
			case "", "0":
				_, _ = fmt.Fprintf(w, `{"status_code":0,"has_more":1,"max_cursor":1001,"aweme_list":[%s]}`, makeNoteNode(srvURL, work1, "第一页图文"))
			case "1001":
				_, _ = w.Write([]byte(`{"status_code":0,"has_more":1,"max_cursor":1002,"aweme_list":[]}`))
			case "1002":
				_, _ = fmt.Fprintf(w, `{"status_code":0,"has_more":0,"max_cursor":0,"aweme_list":[%s]}`, makeNoteNode(srvURL, work3, "第三页图文"))
			default:
				t.Errorf("unexpected max_cursor=%q", cur)
			}
		})

		// Direct DTO check: EmptyFollowupSuggested must be propagated on DouyinUserWorksPage.
		dtoPage, err := b.DouyinUserWorks(context.Background(), secUID, "1001")
		if err != nil || !dtoPage.EmptyFollowupSuggested || !dtoPage.HasMore || dtoPage.NextCursor != "1002" {
			t.Fatalf("DouyinUserWorks Row 4 DTO = (%+v, %v)", dtoPage, err)
		}
		pageReqs.Store(0)

		task, err := b.EnqueueCacheQueue(context.Background(), CacheQueueRequest{
			Site:     "douyin",
			List:     "works",
			User:     secUID,
			UserName: "抖音测试作者",
		})
		if err != nil {
			t.Fatalf("EnqueueCacheQueue: %v", err)
		}
		done := waitQueueTerminal(t, b, task.ID)
		if done.Status != CacheQueueCompleted {
			t.Fatalf("Row 4 single-empty queue ended with status=%s stop=%s", done.Status, done.StopReason)
		}
		if pageReqs.Load() != 3 {
			t.Fatalf("aweme/post calls = %d, want 3", pageReqs.Load())
		}
		for _, id := range []string{work1, work3} {
			if it, ok, err := b.LibraryStore().GetItem("douyin:dynamic:" + id); err != nil || !ok || it.Status != "complete" {
				t.Fatalf("expected Douyin work %s cached complete, got ok=%v status=%q err=%v", id, ok, it.Status, err)
			}
		}
	})

	for _, tc := range []struct {
		name        string
		page3Body   string
		description string
	}{
		{
			name:        "two_consecutive_row4_empty_has_more_1_triggers_risk_control",
			page3Body:   `{"status_code":0,"has_more":1,"max_cursor":1003,"aweme_list":[]}`,
			description: "2nd consecutive empty has_more=1",
		},
		{
			name:        "two_consecutive_empty_second_has_more_0_triggers_risk_control",
			page3Body:   `{"status_code":0,"has_more":0,"max_cursor":0,"aweme_list":[]}`,
			description: "2nd consecutive empty has_more=0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := newDouyinTestBackend(t, func(srvURL string, w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("max_cursor") {
				case "", "0":
					_, _ = fmt.Fprintf(w, `{"status_code":0,"has_more":1,"max_cursor":1001,"aweme_list":[%s]}`, makeNoteNode(srvURL, work1, "第一页图文"))
				case "1001":
					_, _ = w.Write([]byte(`{"status_code":0,"has_more":1,"max_cursor":1002,"aweme_list":[]}`))
				default:
					_, _ = w.Write([]byte(tc.page3Body))
				}
			})

			task, err := b.EnqueueCacheQueue(context.Background(), CacheQueueRequest{
				Site:     "douyin",
				List:     "works",
				User:     secUID,
				UserName: "抖音测试作者",
			})
			if err != nil {
				t.Fatalf("EnqueueCacheQueue: %v", err)
			}
			got := waitQueuePredicate(t, b, task.ID, tc.description, func(q CacheQueueTask) bool {
				return q.Status == CacheQueueWaitingBackoff || q.Status == CacheQueueCompleted
			})
			if got.Status != CacheQueueWaitingBackoff {
				t.Fatalf("%s: status=%q (%s), want waiting_backoff (ErrKindRiskControl)", tc.description, got.Status, got.StopReason)
			}
		})
	}
}

// TestBilibiliDynamicsRepeatedOffsetTerminatesCleanly verifies that when Bilibili
// UserDynamics returns has_more=true with a repeated offset == cursor, full-cache
// terminates cleanly without looping.
func TestBilibiliDynamicsRepeatedOffsetTerminatesCleanly(t *testing.T) {
	t.Parallel()
	const mid int64 = 776655

	var dynCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":0,"data":{"isLogin":true,"mid":10001,"uname":"SelfUP","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
	})
	mux.HandleFunc("/x/polymer/web-dynamic/v1/feed/space", func(w http.ResponseWriter, r *http.Request) {
		n := dynCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		off := r.URL.Query().Get("offset")
		id := fmt.Sprintf("99000000000000%d", n)
		// Both page 1 (offset="") and page 2 (offset="off_repeat") return offset="off_repeat" with has_more=true!
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"has_more": true,
				"offset":   "off_repeat",
				"items": []map[string]any{
					{
						"id_str": id,
						"type":   "DYNAMIC_TYPE_WORD",
						"modules": map[string]any{
							"module_author": map[string]any{"mid": mid, "name": "B站动态UP", "pub_ts": 1720000000 + int(n)},
							"module_dynamic": map[string]any{
								"desc": map[string]any{"text": fmt.Sprintf("合成动态 #%d (reqOffset=%s)", n, off)},
							},
						},
					},
				},
			},
		})
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	b, err := NewBackend(Options{
		Locations: testLocations(t),
		BilibiliOpts: bilibili.ClientOptions{
			AllowLocalhost: true,
			PacingInterval: -1,
			JitterMax:      -1,
			Endpoints: bilibili.Endpoints{
				APIBase:   srv.URL,
				SpaceBase: srv.URL,
			},
		},
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueuePacing: fastTestQueuePacing(),
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer b.Close()
	seedBiliLogin(t, b)

	runCtx, cancelRun := context.WithCancel(context.Background())
	if err := b.dl.Start(runCtx); err != nil {
		cancelRun()
		t.Fatalf("dl.Start: %v", err)
	}
	b.queue.Start(runCtx)
	defer cancelRun()

	task, err := b.EnqueueCacheQueue(context.Background(), CacheQueueRequest{
		Site:     "bilibili",
		List:     "dynamics",
		User:     strconv.FormatInt(mid, 10),
		UserName: "B站动态UP",
	})
	if err != nil {
		t.Fatalf("EnqueueCacheQueue: %v", err)
	}
	done := waitQueueTerminal(t, b, task.ID)
	if done.Status != CacheQueueCompleted {
		t.Fatalf("Bilibili dynamics queue ended with status=%s stop=%s", done.Status, done.StopReason)
	}
	if got := dynCalls.Load(); got != 2 {
		t.Fatalf("UserDynamics calls = %d, want 2 (stalled offset must stop after page 2)", got)
	}
	if done.CachedCount != 2 {
		t.Fatalf("CachedCount = %d, want 2", done.CachedCount)
	}
}

func makeSynthXThriftBottomCursor(sortIndex uint64, anchorID string) string {
	var buf bytes.Buffer
	buf.Write([]byte{0x0c, 0x00, 0x07}) // field 7: struct
	buf.Write([]byte{0x0a, 0x00, 0x01}) // field 1: i64 ephemeral sort index
	var b8 [8]byte
	binary.BigEndian.PutUint64(b8[:], sortIndex)
	buf.Write(b8[:])
	buf.Write([]byte{0x0b, 0x00, 0x02}) // field 2: string anchor tweet ID
	var b4 [4]byte
	binary.BigEndian.PutUint32(b4[:], uint32(len(anchorID)))
	buf.Write(b4[:])
	buf.WriteString(anchorID)
	buf.Write([]byte{0x08, 0x00, 0x03, 0x00, 0x00, 0x00, 0x02}) // field 3: i32 direction=2 (Bottom)
	buf.Write([]byte{0x00, 0x00})                               // inner STOP + outer STOP
	return base64.RawURLEncoding.EncodeToString(buf.Bytes())
}

// TestXFullCacheStopsOnMutatedThriftCursorLoop verifies end-to-end that when X
// UserTweets hits the timeline end and mutates 1 byte of the Thrift i64 field
// while keeping the same anchor tweet ID (even if returning repeated pinned or
// boundary posts), full_cache terminates immediately on the stagnant page
// instead of looping forever.
func TestXFullCacheStopsOnMutatedThriftCursorLoop(t *testing.T) {
	t.Parallel()
	const (
		pinID   = "1791257321273792001"
		orig1ID = "1791257321273792002"
	)
	curBottom1 := makeSynthXThriftBottomCursor(0x1D99AE547D7FF84C, orig1ID)
	curBottom2 := makeSynthXThriftBottomCursor(0x1D99AE547D7FF849, orig1ID)
	if curBottom1 == curBottom2 {
		t.Fatalf("expected mutated raw cursors to differ")
	}

	h := newXServiceTestHarness(t, func(opts *Options) {
		opts.DisableBgWorkers = false
		opts.CacheQueuePacing = fastTestQueuePacing()
	})
	h.loginX(t)
	ctx := context.Background()

	makeTweet := func(id, text string) string {
		return fmt.Sprintf(`{"__typename":"Tweet","rest_id":%q,"core":{"user_results":{"result":%s}},"legacy":{"id_str":%q,"user_id_str":%q,"created_at":"Fri May 17 00:10:00 +0000 2024","full_text":%q}}`,
			id,
			synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, h.xSrv.URL+"/xcdn/creator_avatar.png", "Bio", 1200),
			id, synthXCreatorRestID, text,
		)
	}

	var pagesHit atomic.Int32
	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/"+x.OpUserTweets) {
			return false
		}
		n := pagesHit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			pinInstr := `{"type":"TimelinePinEntry","entry":` + synthXTweetEntry("tweet-"+pinID, makeTweet(pinID, "Pinned original post")) + `}`
			addInstr := `{"type":"TimelineAddEntries","entries":[` +
				synthXTweetEntry("tweet-"+orig1ID, makeTweet(orig1ID, "Boundary original post")) + `,` +
				synthXCursorEntry("cursor-bottom-1", "Bottom", curBottom1) +
				`]}`
			_, _ = w.Write([]byte(`{"data":{"user":{"result":{"__typename":"User","rest_id":"` + synthXCreatorRestID + `","timeline_v2":{"timeline":{"instructions":[` + pinInstr + `,` + addInstr + `]}}}}}}`))
			return true
		}
		// Page 2+: X keeps returning repeated pinned/boundary tweet + mutated Thrift cursor encoding the same anchor ID!
		mutCur := makeSynthXThriftBottomCursor(0x1D99AE547D7FF849-uint64(n), orig1ID)
		if n == 2 {
			mutCur = curBottom2
		}
		pinInstr := `{"type":"TimelinePinEntry","entry":` + synthXTweetEntry("tweet-"+pinID, makeTweet(pinID, "Pinned original post")) + `}`
		addInstr := `{"type":"TimelineAddEntries","entries":[` +
			synthXTweetEntry("tweet-"+orig1ID, makeTweet(orig1ID, "Boundary original post")) + `,` +
			synthXCursorEntry("cursor-bottom-2", "Bottom", mutCur) +
			`]}`
		_, _ = w.Write([]byte(`{"data":{"user":{"result":{"__typename":"User","rest_id":"` + synthXCreatorRestID + `","timeline_v2":{"timeline":{"instructions":[` + pinInstr + `,` + addInstr + `]}}}}}}`))
		return true
	}
	h.mu.Unlock()

	task, err := h.backend.EnqueueCacheQueue(ctx, CacheQueueRequest{
		Site:     "x",
		List:     "posts",
		User:     synthXCreatorRestID,
		UserName: synthXCreatorName,
		Origin:   QueueOriginFullCache,
	})
	if err != nil {
		t.Fatalf("EnqueueCacheQueue(x): %v", err)
	}
	done := waitQueueTerminal(t, h.backend, task.ID)
	if done.Status != CacheQueueCompleted {
		t.Fatalf("X queue ended with status=%s stop=%s note=%s", done.Status, done.StopReason, done.Note)
	}
	if got := pagesHit.Load(); got != 2 {
		t.Fatalf("UserTweets pages fetched = %d, want 2 (mutated Thrift cursor must stop immediately on page 2)", got)
	}
	if !strings.Contains(done.Note, x.VisibleTimelineLimitText) {
		t.Fatalf("expected visible-limit completion note %q, got %q", x.VisibleTimelineLimitText, done.Note)
	}
	for _, id := range []string{pinID, orig1ID} {
		it, ok, err := h.backend.LibraryStore().GetItem("x:dynamic:" + id)
		if err != nil || !ok || it.Status != "complete" {
			t.Fatalf("expected X post %s cached complete, got ok=%v status=%q err=%v", id, ok, it.Status, err)
		}
	}
}

// TestCacheQueueCanAdvanceCursorDetectsMutatedXThriftCursor verifies that the
// service-layer cursor guard itself stops mutated X Thrift cursors on both
// non-empty and empty pages.
func TestCacheQueueCanAdvanceCursorDetectsMutatedXThriftCursor(t *testing.T) {
	t.Parallel()
	cur1 := makeSynthXThriftBottomCursor(0x1D99AE547D7FF84C, "1791257321273793001")
	cur2SameAnchor := makeSynthXThriftBottomCursor(0x1D99AE547D7FF849, "1791257321273793001")
	cur3NextAnchor := makeSynthXThriftBottomCursor(0x1D99AE547D7FF840, "1791257321273793000")

	if _, canAdv := canAdvanceQueuePageCursor(site.X, "posts", cur1, cur2SameAnchor, true, true); canAdv {
		t.Fatalf("canAdvanceQueuePageCursor(site.X) must reject mutated Thrift cursor with identical anchor")
	}
	if reason := queueCursorGuardReason(site.X, cur1, cur2SameAnchor, cur2SameAnchor); reason != "cursor_stalled" {
		t.Fatalf("queueCursorGuardReason(site.X) = %q, want cursor_stalled", reason)
	}
	if clean, canAdv := canAdvanceQueuePageCursor(site.X, "posts", cur1, cur3NextAnchor, true, true); !canAdv || clean != cur3NextAnchor {
		t.Fatalf("canAdvanceQueuePageCursor(site.X) with advancing anchor = (%q, %v), want (%q, true)", clean, canAdv, cur3NextAnchor)
	}

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueuePacing: fastTestQueuePacing(),
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer b.Close()
	seedBiliLogin(t, b)
	// Seed minimal X login record so queue worker runs site.X jobs.
	if _, err := b.xCred.SaveVerifiedXManual(
		map[string]string{"auth_token": "SYNTH_QUEUE_X", "ct0": "SynthQueueCT0"},
		credential.XProfile{RestID: "1000000000000000090", ScreenName: "synth_x_self", Name: "SynthXSelf"},
	); err != nil {
		t.Fatalf("save X cred: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.queue.Start(ctx)

	var calls atomic.Int32
	task, err := b.enqueueCacheQueueWithPager(site.X, "posts", "1000000000000000099", CacheQueueRequest{
		Site: "x", List: "posts", User: "1000000000000000099", UserName: "XCursorGuard",
	}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
		n := calls.Add(1)
		if n == 1 {
			return nil, cur1, true, nil
		}
		return nil, cur2SameAnchor, true, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	done := waitQueueTerminal(t, b, task.ID)
	if done.Status != CacheQueueCompleted || calls.Load() != 2 {
		t.Fatalf("empty page with mutated X Thrift cursor: status=%s calls=%d, want completed/2", done.Status, calls.Load())
	}
}

// TestCacheQueueAllSeenPagesCappedWhileAlreadyCachedHistoryContinues verifies:
//   - Consecutive API pages whose items are all already in entry.rt.seenKeys (zero new keys)
//     are bounded by maxConsecutiveEmptyQueuePages even with distinct opaque cursors.
//   - Interleaving empty pages and all-seen pages does not reset consecutiveEmptyPages.
//   - Contrast: scanning 25 pages (> maxConsecutiveEmptyQueuePages) of distinct items already
//     cached in the local library (markSkipped) MUST NOT trip the cap and MUST reach page 26.
func TestCacheQueueAllSeenPagesCappedWhileAlreadyCachedHistoryContinues(t *testing.T) {
	t.Parallel()

	newQueueBackend := func(t *testing.T) *Backend {
		t.Helper()
		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueuePacing: fastTestQueuePacing(),
		})
		if err != nil {
			t.Fatalf("NewBackend: %v", err)
		}
		t.Cleanup(func() { _ = b.Close() })
		seedBiliLogin(t, b)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		b.queue.Start(ctx)
		return b
	}

	t.Run("consecutive_all_seen_pages_bounded_by_cap", func(t *testing.T) {
		b := newQueueBackend(t)
		const dupKey = "bilibili:dynamic:541001"
		var calls atomic.Int32
		task, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "54100", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "54100", UserName: "AllSeenUP",
		}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			n := calls.Add(1)
			if n > int32(maxConsecutiveEmptyQueuePages+15) {
				return nil, "", false, nil
			}
			return []queueCandidate{{
				key:   dupKey,
				title: "repeated-pin",
				enqueue: func(context.Context) (queueEnqueued, error) {
					return queueEnqueued{itemKey: dupKey, title: "repeated-pin"}, nil
				},
			}}, fmt.Sprintf("seen_cur_%d", n), true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		done := waitQueueTerminal(t, b, task.ID)
		if done.Status != CacheQueueCompleted {
			t.Fatalf("all-seen cap status=%s stop=%s", done.Status, done.StopReason)
		}
		// Page 1 introduces dupKey; next (maxConsecutiveEmptyQueuePages + 1) pages are all-seen -> cap stops.
		wantCalls := int32(1 + maxConsecutiveEmptyQueuePages + 1)
		if got := calls.Load(); got != wantCalls {
			t.Fatalf("all-seen page calls = %d, want %d (1 + cap=%d + 1)", got, wantCalls, maxConsecutiveEmptyQueuePages)
		}
		if done.CachedCount != 1 || done.SkippedCount != 0 {
			t.Fatalf("counts = (cached=%d skipped=%d), want (1, 0)", done.CachedCount, done.SkippedCount)
		}
		if done.Note == "" {
			t.Fatal("expected completion Note when stopping at consecutive all-seen page cap")
		}
	})

	t.Run("interleaved_empty_and_all_seen_pages_do_not_reset_cap", func(t *testing.T) {
		b := newQueueBackend(t)
		const dupKey = "bilibili:dynamic:542001"
		var calls atomic.Int32
		task, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "54200", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "54200", UserName: "InterleaveUP",
		}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			n := calls.Add(1)
			if n > int32(maxConsecutiveEmptyQueuePages+15) {
				return nil, "", false, nil
			}
			if n == 1 || n%2 == 1 {
				return []queueCandidate{{
					key:   dupKey,
					title: "repeated-pin",
					enqueue: func(context.Context) (queueEnqueued, error) {
						return queueEnqueued{itemKey: dupKey, title: "repeated-pin"}, nil
					},
				}}, fmt.Sprintf("mix_cur_%d", n), true, nil
			}
			return nil, fmt.Sprintf("mix_cur_%d", n), true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		done := waitQueueTerminal(t, b, task.ID)
		if done.Status != CacheQueueCompleted {
			t.Fatalf("interleaved cap status=%s stop=%s", done.Status, done.StopReason)
		}
		wantCalls := int32(1 + maxConsecutiveEmptyQueuePages + 1)
		if got := calls.Load(); got != wantCalls {
			t.Fatalf("interleaved page calls = %d, want %d", got, wantCalls)
		}
		if done.Note == "" {
			t.Fatal("expected completion Note on interleaved empty/all-seen cap")
		}
	})

	t.Run("25_pages_of_already_cached_library_items_not_falsely_stopped", func(t *testing.T) {
		b := newQueueBackend(t)
		const cachedPages = 25
		if cachedPages <= maxConsecutiveEmptyQueuePages {
			t.Fatalf("test invariant: cachedPages (%d) must exceed maxConsecutiveEmptyQueuePages (%d)", cachedPages, maxConsecutiveEmptyQueuePages)
		}
		for i := 1; i <= cachedPages; i++ {
			rawID := fmt.Sprintf("543%03d", i)
			dir := filepath.Join(b.loc.DefaultCacheDir, "bilibili", "54300_CachedUP", "dynamics", rawID)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := b.LibraryStore().SaveItem(dir, library.ItemMetadata{
				ID:                   "dynamic:" + rawID,
				Site:                 "bilibili",
				Kind:                 "dynamic",
				DynamicType:          "DYNAMIC_TYPE_WORD",
				Title:                fmt.Sprintf("已缓存历史动态 #%d", i),
				Text:                 fmt.Sprintf("已缓存历史动态 #%d", i),
				Author:               library.ItemAuthor{Mid: 54300, Name: "CachedUP"},
				Status:               "complete",
				CacheStandardVersion: library.SiteCacheStandardVersion("bilibili", "dynamic"),
			}); err != nil {
				t.Fatalf("SaveItem %d: %v", i, err)
			}
		}

		var calls atomic.Int32
		const finalNewKey = "bilibili:dynamic:543999"
		task, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "54300", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "54300", UserName: "CachedUP",
		}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			n := int(calls.Add(1))
			if n <= cachedPages {
				key := fmt.Sprintf("bilibili:dynamic:543%03d", n)
				return []queueCandidate{{
					key:   key,
					title: fmt.Sprintf("已缓存历史动态 #%d", n),
					inspectCached: func(library.ItemMetadata, string) cachedInspectDecision {
						return cachedInspectDecision{action: inspectSkipNoOp}
					},
					enqueue: func(context.Context) (queueEnqueued, error) {
						return queueEnqueued{itemKey: key, title: "should-not-enqueue"}, nil
					},
				}}, fmt.Sprintf("hist_cur_%d", n), true, nil
			}
			return []queueCandidate{{
				key:   finalNewKey,
				title: "第26页未缓存旧动态",
				enqueue: func(context.Context) (queueEnqueued, error) {
					return queueEnqueued{itemKey: finalNewKey, title: "第26页未缓存旧动态"}, nil
				},
			}}, "", false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		done := waitQueueTerminal(t, b, task.ID)
		if done.Status != CacheQueueCompleted {
			t.Fatalf("already-cached scan status=%s stop=%s note=%s", done.Status, done.StopReason, done.Note)
		}
		if got := calls.Load(); got != cachedPages+1 {
			t.Fatalf("already-cached scan calls = %d, want %d (must not stop at cap=%d)", got, cachedPages+1, maxConsecutiveEmptyQueuePages)
		}
		if done.SkippedCount != cachedPages || done.CachedCount != 1 {
			t.Fatalf("already-cached scan counts = (skipped=%d cached=%d), want (%d, 1)", done.SkippedCount, done.CachedCount, cachedPages)
		}
		if done.Note != "" {
			t.Fatalf("already-cached scan must not set cap Note, got %q", done.Note)
		}
	})
}
