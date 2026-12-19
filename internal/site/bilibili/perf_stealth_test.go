package bilibili

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/credential"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

func TestDanmakuWBIPersistenceAndClearCachesReset(t *testing.T) {
	t.Parallel()
	var unsignedHits atomic.Int32
	var wbiHits atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		unsignedHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
	})
	mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		wbiHits.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(nil) // empty valid protobuf reply
	})

	client, _, _ := newTestLoggedClient(t, mux, -1)
	ctx := context.Background()

	// Video 1 hits -352 on unsigned seg.so, falls back to WBI, and remembers danmakuUseWBI=true.
	if _, err := client.DanmakuXMLWithOptions(ctx, 1001, 10, DanmakuOptions{AID: 10001}); err != nil {
		t.Fatalf("first DanmakuXML: %v", err)
	}
	if unsignedHits.Load() != 1 || wbiHits.Load() != 1 {
		t.Fatalf("after video 1: unsigned=%d wbi=%d, want 1/1", unsignedHits.Load(), wbiHits.Load())
	}

	// Video 2 goes WBI-first with 0 unsigned -352 probes!
	if _, err := client.DanmakuXMLWithOptions(ctx, 1002, 10, DanmakuOptions{AID: 10002}); err != nil {
		t.Fatalf("second DanmakuXML: %v", err)
	}
	if unsignedHits.Load() != 1 || wbiHits.Load() != 2 {
		t.Fatalf("after video 2: unsigned=%d wbi=%d, want 1/2", unsignedHits.Load(), wbiHits.Load())
	}

	// ClearCaches resets remembered preference.
	client.ClearCaches()
	client.SetWBIKeys("7cd084941338484aae1ad9425b84077c", "4932caff0ff746eab6f01bf08b70ac45")
	if _, err := client.DanmakuXMLWithOptions(ctx, 1003, 10, DanmakuOptions{AID: 10003}); err != nil {
		t.Fatalf("third DanmakuXML after ClearCaches: %v", err)
	}
	if unsignedHits.Load() != 2 || wbiHits.Load() != 3 {
		t.Fatalf("after ClearCaches: unsigned=%d wbi=%d, want 2/3", unsignedHits.Load(), wbiHits.Load())
	}
}

func TestWBIRetryGatedByKeyAge60Seconds(t *testing.T) {
	t.Parallel()
	var navCalls atomic.Int32
	var viewCalls atomic.Int32
	var mu sync.Mutex
	now := time.Unix(1700000000, 0).UTC()

	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
		navCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"isLogin": true,
				"wbi_img": map[string]any{
					"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
					"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
				},
			},
		})
	})
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		viewCalls.Add(1)
		_, _ = w.Write([]byte(`{"code":-352,"message":"risk control"}`))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	credPath := filepath.Join(t.TempDir(), "cred.dpapi")
	store, _, err := credential.Open(credPath)
	testutil.NoError(t, err)
	_, _ = store.SaveManual("SESSDATA=s1; bili_jct=c1; DedeUserID=10001", "rt")
	client := NewClient(ClientOptions{
		CredStore: store,
		Endpoints: Endpoints{
			APIBase: srv.URL, PassportBase: srv.URL, WWWBase: srv.URL,
			SpaceBase: srv.URL, DynamicBase: srv.URL, LiveAPIBase: srv.URL, LiveWebBase: srv.URL,
		},
		PacingInterval: -1,
		AllowLocalhost: true,
		NowFunc: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
	})

	// 1st call: fetches nav (key age 0s), hits -352 -> fresh key (<60s) must NOT double-fire nav+retry!
	if _, err := client.VideoDetail(context.Background(), "BV1gate000001"); err == nil {
		t.Fatal("expected -352 error")
	}
	if navCalls.Load() != 1 || viewCalls.Load() != 1 {
		t.Fatalf("fresh key -352: nav=%d view=%d, want 1/1", navCalls.Load(), viewCalls.Load())
	}

	// Advance clock by 30s (< 60s): still no nav+retry.
	mu.Lock()
	now = now.Add(30 * time.Second)
	mu.Unlock()
	if _, err := client.VideoDetail(context.Background(), "BV1gate000001"); err == nil {
		t.Fatal("expected -352 error at +30s")
	}
	if navCalls.Load() != 1 || viewCalls.Load() != 2 {
		t.Fatalf("+30s key -352: nav=%d view=%d, want 1/2", navCalls.Load(), viewCalls.Load())
	}

	// Advance clock by 65s (> 60s): allowed 1 nav refresh + 1 retry!
	mu.Lock()
	now = now.Add(65 * time.Second)
	mu.Unlock()
	if _, err := client.VideoDetail(context.Background(), "BV1gate000001"); err == nil {
		t.Fatal("expected -352 error at +95s")
	}
	if navCalls.Load() != 2 || viewCalls.Load() != 4 {
		t.Fatalf("+95s stale key -352: nav=%d view=%d, want 2/4", navCalls.Load(), viewCalls.Load())
	}
}

func TestSubtitleBytesOffAPIPacingAndSendsBrowserHeaders(t *testing.T) {
	t.Parallel()
	var gotReferer, gotAccept, gotSecFetchSite, gotSecFetchMode, gotSecFetchDest, gotSecChUA, gotCookie string
	mux := http.NewServeMux()
	mux.HandleFunc("/bfs/subtitle/test.json", func(w http.ResponseWriter, r *http.Request) {
		gotReferer = r.Header.Get("Referer")
		gotAccept = r.Header.Get("Accept")
		gotSecFetchSite = r.Header.Get("Sec-Fetch-Site")
		gotSecFetchMode = r.Header.Get("Sec-Fetch-Mode")
		gotSecFetchDest = r.Header.Get("Sec-Fetch-Dest")
		gotSecChUA = r.Header.Get("Sec-Ch-Ua")
		gotCookie = r.Header.Get("Cookie")
		_, _ = w.Write([]byte(`{"body":[{"from":0,"to":1,"content":"hi"}]}`))
	})

	client, _, srv := newTestLoggedClient(t, mux, -1)
	var apiGuardCalls atomic.Int32
	client.automationMu.Lock()
	client.automaticGuard = func() error {
		apiGuardCalls.Add(1)
		return &SiteError{Site: site.Bilibili, Kind: site.ErrKindQuota, Message: "quota blocked"}
	}
	client.automationMu.Unlock()

	// Even with automatic API quota blocked, subtitle static CDN fetch must succeed off beginAPI.
	ctx := WithAutomaticRequests(context.Background(), "download")
	body, err := client.subtitleBytes(ctx, srv.URL+"/bfs/subtitle/test.json")
	if err != nil {
		t.Fatalf("subtitleBytes: %v", err)
	}
	if !strings.Contains(string(body), `"content":"hi"`) {
		t.Fatalf("unexpected subtitle body: %q", string(body))
	}
	if apiGuardCalls.Load() != 0 {
		t.Fatalf("subtitleBytes hit beginAPI automatic guard %d times, want 0", apiGuardCalls.Load())
	}
	if gotReferer != "https://www.bilibili.com/" || !strings.Contains(gotAccept, "application/json") {
		t.Fatalf("subtitle headers Referer=%q Accept=%q", gotReferer, gotAccept)
	}
	if gotSecFetchSite != "cross-site" || gotSecFetchMode != "cors" || gotSecFetchDest != "empty" || gotSecChUA == "" {
		t.Fatalf("subtitle sec headers site=%q mode=%q dest=%q ua=%q", gotSecFetchSite, gotSecFetchMode, gotSecFetchDest, gotSecChUA)
	}
	if gotCookie != "" {
		t.Fatalf("subtitle CDN request leaked Cookie header: %q", gotCookie)
	}
}

func TestWBIKeyTTL6hWebIDCache256AndRealisticDMImg(t *testing.T) {
	t.Parallel()
	var navCalls atomic.Int32
	var spaceHTMLCalls atomic.Int32
	var gotDMImgStr, gotDMCoverStr, gotDMInter string
	var mu sync.Mutex
	now := time.Unix(1700000000, 0).UTC()

	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
		navCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"isLogin": true,
				"wbi_img": map[string]any{
					"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
					"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
				},
			},
		})
	})
	mux.HandleFunc("/x/space/wbi/arc/search", func(w http.ResponseWriter, r *http.Request) {
		gotDMImgStr = r.URL.Query().Get("dm_img_str")
		gotDMCoverStr = r.URL.Query().Get("dm_cover_img_str")
		gotDMInter = r.URL.Query().Get("dm_img_inter")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"list": map[string]any{"vlist": []any{}},
				"page": map[string]any{"pn": 1, "ps": 30, "count": 0},
			},
		})
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		spaceHTMLCalls.Add(1)
		mid := strings.Trim(r.URL.Path, "/")
		_, _ = fmt.Fprintf(w, `<script id="__RENDER_DATA__" type="application/json">{"access_id":"webid_%s"}</script>`, mid)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	credPath := filepath.Join(t.TempDir(), "cred.dpapi")
	store, _, err := credential.Open(credPath)
	testutil.NoError(t, err)
	_, _ = store.SaveManual("SESSDATA=s1; bili_jct=c1; DedeUserID=10001", "rt")
	client := NewClient(ClientOptions{
		CredStore: store,
		Endpoints: Endpoints{
			APIBase: srv.URL, PassportBase: srv.URL, WWWBase: srv.URL,
			SpaceBase: srv.URL, DynamicBase: srv.URL, LiveAPIBase: srv.URL, LiveWebBase: srv.URL,
		},
		PacingInterval: -1,
		AllowLocalhost: true,
		NowFunc: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		},
	})

	ctx := context.Background()
	// 24 distinct UIDs must all stay cached (old cap was 16!).
	for i := int64(1); i <= 24; i++ {
		if _, err := client.UserVideos(ctx, 9000+i, 1, 30, "", ""); err != nil {
			t.Fatalf("UserVideos uid %d: %v", 9000+i, err)
		}
	}
	if navCalls.Load() != 1 {
		t.Fatalf("navCalls = %d, want 1", navCalls.Load())
	}
	if spaceHTMLCalls.Load() != 24 {
		t.Fatalf("spaceHTMLCalls = %d, want 24", spaceHTMLCalls.Load())
	}
	// Verify realistic dm_img_* values (never "no webgl" / [0,0,0]).
	if gotDMImgStr == "" || gotDMCoverStr == "" || strings.Contains(gotDMInter, "[0,0,0]") {
		t.Fatalf("unexpected dm_img params: str=%q cover=%q inter=%q", gotDMImgStr, gotDMCoverStr, gotDMInter)
	}

	// Re-query UID 9001 after 3h (within 4h webID TTL & 6h WBI TTL): 0 nav, 0 space HTML!
	mu.Lock()
	now = now.Add(3 * time.Hour)
	mu.Unlock()
	if _, err := client.UserVideos(ctx, 9001, 1, 30, "", ""); err != nil {
		t.Fatalf("UserVideos cached uid 9001 at +3h: %v", err)
	}
	if navCalls.Load() != 1 || spaceHTMLCalls.Load() != 24 {
		t.Fatalf("at +3h expected cache hit: nav=%d spaceHTML=%d, want 1/24", navCalls.Load(), spaceHTMLCalls.Load())
	}

	// Advance past 6h WBI TTL -> nav refreshes once.
	mu.Lock()
	now = now.Add(4 * time.Hour)
	mu.Unlock()
	if _, err := client.UserVideos(ctx, 9001, 1, 30, "", ""); err != nil {
		t.Fatalf("UserVideos at +7h: %v", err)
	}
	if navCalls.Load() != 2 {
		t.Fatalf("at +7h navCalls = %d, want 2", navCalls.Load())
	}
}

func TestAccountReferersAndLiveRoomPlayInfoDedupAndWBIFallback(t *testing.T) {
	t.Parallel()
	var toViewRef, historyRef string
	var livePlayCalls atomic.Int32
	var livePlayWBICalls atomic.Int32
	var requestedQNs []string

	mux := http.NewServeMux()
	mux.HandleFunc("/x/v2/history/toview/web", func(w http.ResponseWriter, r *http.Request) {
		toViewRef = r.Header.Get("Referer")
		_, _ = w.Write([]byte(`{"code":0,"data":{"count":0,"list":[]}}`))
	})
	mux.HandleFunc("/x/web-interface/history/cursor", func(w http.ResponseWriter, r *http.Request) {
		historyRef = r.Header.Get("Referer")
		_, _ = w.Write([]byte(`{"code":0,"data":{"cursor":{"max":0,"view_at":0,"business":""},"list":[]}}`))
	})
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		call := livePlayCalls.Add(1)
		qn := r.URL.Query().Get("qn")
		requestedQNs = append(requestedQNs, qn)
		hasWBI := r.URL.Query().Get("w_rid") != ""
		if hasWBI {
			livePlayWBICalls.Add(1)
		}
		// 1st call returns -352 on unsigned request -> must trigger WBI fallback!
		if call == 1 && !hasWBI {
			_, _ = w.Write([]byte(`{"code":-352,"message":"risk"}`))
			return
		}
		curQN, _ := strconv.Atoi(qn)
		if curQN == 0 {
			curQN = 10000
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id":     7788,
				"uid":         10001,
				"live_status": 1,
				"live_time":   1794024000,
				"playurl_info": map[string]any{
					"playurl": map[string]any{
						"stream": []map[string]any{{
							"protocol_name": "http_hls",
							"format": []map[string]any{{
								"format_name": "fmp4",
								"codec": []map[string]any{{
									"codec_name": "avc",
									"current_qn": curQN,
									"accept_qn":  []int{25000, 10000},
									"base_url":   "/hls/live.m3u8",
									"url_info":   []map[string]any{{"host": "https://cdn.example.com", "extra": ""}},
								}},
							}},
						}},
					},
				},
			},
		})
	})

	client, _, _ := newTestLoggedClient(t, mux, -1)
	ctx := context.Background()

	if _, err := client.ToView(ctx, 20, false); err != nil {
		t.Fatalf("ToView: %v", err)
	}
	if toViewRef != "https://www.bilibili.com/watchlater/" {
		t.Fatalf("ToView Referer = %q", toViewRef)
	}
	if _, err := client.WatchHistory(ctx, HistoryCursor{}); err != nil {
		t.Fatalf("WatchHistory: %v", err)
	}
	if historyRef != "https://www.bilibili.com/account/history" {
		t.Fatalf("WatchHistory Referer = %q", historyRef)
	}

	// First LiveRoomPlayInfo: call 1 unsigned (-352) -> call 2 WBI (qn=10000, discovers 25000) -> call 3 (qn=25000).
	sel1, err := client.LiveRoomPlayInfo(ctx, 7788, []string{"avc"})
	if err != nil {
		t.Fatalf("first LiveRoomPlayInfo: %v", err)
	}
	if sel1.Quality != 25000 || sel1.LiveTime != 1794024000 {
		t.Fatalf("sel1 = %+v, want qn=25000 live_time=1794024000", sel1)
	}
	if livePlayWBICalls.Load() == 0 {
		t.Fatal("expected WBI fallback on -352 for getRoomPlayInfo")
	}
	callsAfterFirst := livePlayCalls.Load()

	// Second LiveRoomPlayInfo for same room: uses remembered max QN 25000 directly -> ONLY 1 call!
	sel2, err := client.LiveRoomPlayInfo(ctx, 7788, []string{"avc"})
	if err != nil {
		t.Fatalf("second LiveRoomPlayInfo: %v", err)
	}
	if sel2.Quality != 25000 {
		t.Fatalf("sel2.Quality = %d, want 25000", sel2.Quality)
	}
	if delta := livePlayCalls.Load() - callsAfterFirst; delta != 1 {
		t.Fatalf("second LiveRoomPlayInfo made %d requests (qns=%v), want 1", delta, requestedQNs)
	}
}
