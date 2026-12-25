package download

import (
	"bytes"
	"context"
	"image/color"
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

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

type fakeXSitePlanner struct {
	mu       sync.Mutex
	plans    map[string]func(call int) (site.DownloadPlan, error)
	workPlan map[string]func(call int) (WorkDownloadPlan, error)
	calls    map[string]int
	authErr  error
	reported []error
}

func newFakeXSitePlanner() *fakeXSitePlanner {
	return &fakeXSitePlanner{
		plans:    make(map[string]func(call int) (site.DownloadPlan, error)),
		workPlan: make(map[string]func(call int) (WorkDownloadPlan, error)),
		calls:    make(map[string]int),
	}
}

func (p *fakeXSitePlanner) SiteID() site.ID { return site.X }

func (p *fakeXSitePlanner) RequireAuth(_ string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.authErr
}

func (p *fakeXSitePlanner) ReportAutomaticError(_ context.Context, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reported = append(p.reported, err)
}

func (p *fakeXSitePlanner) setSitePlan(targetID string, fn func(call int) (site.DownloadPlan, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.plans[targetID] = fn
}

func (p *fakeXSitePlanner) setWorkPlan(targetID string, fn func(call int) (WorkDownloadPlan, error)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.workPlan[targetID] = fn
}

func (p *fakeXSitePlanner) callCount(targetID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[targetID]
}

func (p *fakeXSitePlanner) reportedCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.reported)
}

func (p *fakeXSitePlanner) PlanWorkDownload(_ context.Context, targetID string, _ WorkPlanOptions) (WorkDownloadPlan, error) {
	p.mu.Lock()
	p.calls[targetID]++
	call := p.calls[targetID]
	wfn := p.workPlan[targetID]
	sfn := p.plans[targetID]
	p.mu.Unlock()
	if wfn != nil {
		return wfn(call)
	}
	if sfn != nil {
		sp, err := sfn(call)
		if err != nil {
			return WorkDownloadPlan{}, err
		}
		return convertSiteDownloadPlan(sp), nil
	}
	return WorkDownloadPlan{}, &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Message: "X 帖子不存在"}
}

func TestXSingleVideoMoovReorderResumeExpiryRefreshCDNSecurityHLSOnlyAndZeroLeak(t *testing.T) {
	t.Parallel()
	mp4Payload := buildProgressiveWithoutElst(t, true, true, 12*1024) // tail-moov progressive MP4 (>12 KiB)
	jpegPayload := syntheticJPEGMini()

	// Build a valid audio-only MP4 (no video track) for no-video-track rejection testing.
	audioM4S, err := BuildSyntheticAudioM4S(90)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	audioOnlyPath := filepath.Join(t.TempDir(), "x-audio-only.mp4")
	if _, err := DefragmentFMP4Bytes(audioM4S, audioOnlyPath); err != nil {
		t.Fatalf("DefragmentFMP4Bytes: %v", err)
	}
	audioOnlyMP4, err := os.ReadFile(audioOnlyPath)
	if err != nil {
		t.Fatalf("read audio-only mp4: %v", err)
	}

	const (
		expiredTok   = "XExpiredTokenSentinel001"
		freshTok     = "XFreshTokenSentinel002"
		authTok      = "XAuthCookieSentinel003"
		ct0Tok       = "XCt0CookieSentinel004"
		kdtTok       = "XKdtCookieSentinel005"
		authorRestID = "1000000000000000001"
	)

	var (
		mu              sync.Mutex
		seenCookies     []string
		seenReferers    []string
		seenOrigins     []string
		resumeRangeHdrs []string
		fresh403Ranges  []string
		fresh404Ranges  []string
		fresh410Ranges  []string
		expired403Hits  atomic.Int32
		expired404Hits  atomic.Int32
		expired410Hits  atomic.Int32
		disconnectHits  atomic.Int32
		hlsHits         atomic.Int32
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if c := r.Header.Get("Cookie"); c != "" {
			seenCookies = append(seenCookies, c)
		}
		if ref := r.Header.Get("Referer"); ref != "" {
			seenReferers = append(seenReferers, ref)
		}
		if ori := r.Header.Get("Origin"); ori != "" {
			seenOrigins = append(seenOrigins, ori)
		}
		mu.Unlock()

		host := strings.ToLower(r.Host)
		if host == "" {
			host = strings.ToLower(r.URL.Host)
		}
		switch {
		case host == "pbs.twimg.com" && r.URL.Path == "/ext_tw_video_thumb/1000000000000000009/pu/img/cover01.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(jpegPayload)))
			_, _ = w.Write(jpegPayload)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/disconnect_resume.mp4":
			hit := disconnectHits.Add(1)
			if hit == 1 {
				// Simulate a mid-segment disconnect after writing 2048 bytes of a 4096-byte segment.
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Content-Range", "bytes 0-4095/"+strconv.Itoa(len(mp4Payload)))
				w.Header().Set("Content-Length", "4096")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(mp4Payload[:2048])
				return
			}
			mu.Lock()
			resumeRangeHdrs = append(resumeRangeHdrs, r.Header.Get("Range"))
			mu.Unlock()
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/expired_403.mp4":
			if expired403Hits.Add(1) == 1 {
				serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)
				return
			}
			w.WriteHeader(http.StatusForbidden)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/fresh_403.mp4":
			mu.Lock()
			fresh403Ranges = append(fresh403Ranges, r.Header.Get("Range"))
			mu.Unlock()
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/expired_404.mp4":
			if expired404Hits.Add(1) == 1 {
				serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)
				return
			}
			w.WriteHeader(http.StatusNotFound)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/fresh_404.mp4":
			mu.Lock()
			fresh404Ranges = append(fresh404Ranges, r.Header.Get("Range"))
			mu.Unlock()
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/expired_410.mp4":
			if expired410Hits.Add(1) == 1 {
				serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)
				return
			}
			w.WriteHeader(http.StatusGone)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/fresh_410.mp4":
			mu.Lock()
			fresh410Ranges = append(fresh410Ranges, r.Header.Get("Range"))
			mu.Unlock()
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/always_403.mp4":
			w.WriteHeader(http.StatusForbidden)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/ok_video.mp4":
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/audio_only.mp4":
			serveRangeBytes(w, r, audioOnlyMP4, "video/mp4", 0, nil)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/disguised_html.mp4":
			body := []byte("<!DOCTYPE html><html><body>Access Denied</body></html>")
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/disguised_json.mp4":
			body := []byte(`{"errors":[{"message":"Media token expired"}]}`)
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = w.Write(body)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/1/pu/vid/redirect_evil.mp4":
			http.Redirect(w, r, "https://evil.example/hijack.mp4", http.StatusFound)

		case host == "video.twimg.com" && strings.HasSuffix(r.URL.Path, ".m3u8"):
			hlsHits.Add(1)
			w.Header().Set("Content-Type", "application/x-mpegURL")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n"))

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, dbPath, eventBuf := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetChunkSize(4096)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})

	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)

	// Intentionally pass non-empty Referer/Origin and PublicRedirects=true to verify normalizeXMediaTransport clears all three!
	dirtyTransport := site.XMediaTransport("TRACE-X-Test-UA", false)
	dirtyTransport.Referer = "https://x.com/"
	dirtyTransport.Origin = "https://x.com"
	dirtyTransport.PublicRedirects = true

	// 1. Disconnect mid-segment -> Range resume from byte 2048 -> tail-moov relocated to front!
	const idResume = "1000000000000000101"
	planner.setSitePlan(idResume, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + idResume,
			TargetID:     idResume,
			Kind:         "single_mp4",
			CanonicalURL: "https://x.com/synthetic_creator/status/" + idResume + "?auth_token=" + authTok,
			AuthorUID:    "00" + authorRestID,
			AuthorName:   "合成 X 创作者",
			AuthorFace:   "https://pbs.twimg.com/profile_images/1/avatar.jpg?ct0=" + ct0Tok + "&kdt=" + kdtTok,
			Title:        "断点续传与 moov 前置测试",
			Desc:         "单视频完整正文",
			PubTs:        1763800100,
			DurationSec:  2,
			VideoCodec:   "avc",
			QualityLabel: "1080p",
			Width:        1280,
			Height:       720,
			VideoURLs:    []string{"https://video.twimg.com/ext_tw_video/1/pu/vid/disconnect_resume.mp4?tag=12&token=" + expiredTok},
			CoverURLs:    []string{"https://pbs.twimg.com/ext_tw_video_thumb/1000000000000000009/pu/img/cover01.jpg?token=" + expiredTok},
			Media:        dirtyTransport,
		}, nil
	})
	tResume, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idResume})
	if err != nil {
		t.Fatalf("EnqueueXWork disconnect resume: %v", err)
	}
	doneResume := waitForTaskTerminal(t, mgr, tResume.TaskID, 10*time.Second)
	if doneResume.Status != "completed" {
		t.Fatalf("disconnect resume status=%s err=%s", doneResume.Status, doneResume.ErrorMessage)
	}
	mu.Lock()
	if len(resumeRangeHdrs) == 0 || !strings.HasPrefix(resumeRangeHdrs[0], "bytes=2048-") {
		t.Fatalf("expected Range resume from byte 2048 after disconnect, got %v", resumeRangeHdrs)
	}
	mu.Unlock()
	metaResume, ok, err := libStore.GetItem("x:dynamic:" + idResume)
	if err != nil || !ok {
		t.Fatalf("GetItem(x:dynamic:%s): ok=%v err=%v", idResume, ok, err)
	}
	wantDir := filepath.Join(libStore.CacheDir(), "x", authorRestID, "posts", idResume)
	if filepath.Clean(metaResume.ItemDir) != filepath.Clean(wantDir) {
		t.Fatalf("ItemDir = %q, want %q", metaResume.ItemDir, wantDir)
	}
	if metaResume.Kind != "dynamic" || metaResume.Status != "complete" || metaResume.Author.UID != authorRestID {
		t.Fatalf("unexpected metaResume: kind=%q status=%q uid=%q", metaResume.Kind, metaResume.Status, metaResume.Author.UID)
	}
	summaryResume, err := InspectMP4File(filepath.Join(metaResume.ItemDir, "video.mp4"))
	if err != nil || !summaryResume.MoovBeforeMdat {
		t.Fatalf("expected tail-moov relocated to front in video.mp4, err=%v summary=%+v", err, summaryResume)
	}
	if _, err := os.Stat(filepath.Join(metaResume.ItemDir, "cover.jpg")); err != nil {
		t.Fatalf("expected cover.jpg: %v", err)
	}

	// 2. Expired media URL (403, 404, 410) mid-file -> refresh AT MOST ONCE via TweetDetail & Range resume from byte 4096.
	expiryCases := []struct {
		code       int
		statusID   string
		expiredURL string
		freshURL   string
		ranges     *[]string
	}{
		{403, "1000000000000000102", "https://video.twimg.com/ext_tw_video/1/pu/vid/expired_403.mp4?token=" + expiredTok, "https://video.twimg.com/ext_tw_video/1/pu/vid/fresh_403.mp4?token=" + freshTok, &fresh403Ranges},
		{404, "1000000000000000103", "https://video.twimg.com/ext_tw_video/1/pu/vid/expired_404.mp4?token=" + expiredTok, "https://video.twimg.com/ext_tw_video/1/pu/vid/fresh_404.mp4?token=" + freshTok, &fresh404Ranges},
		{410, "1000000000000000104", "https://video.twimg.com/ext_tw_video/1/pu/vid/expired_410.mp4?token=" + expiredTok, "https://video.twimg.com/ext_tw_video/1/pu/vid/fresh_410.mp4?token=" + freshTok, &fresh410Ranges},
	}
	for _, tc := range expiryCases {
		tc := tc
		planner.setSitePlan(tc.statusID, func(call int) (site.DownloadPlan, error) {
			u := tc.expiredURL
			if call >= 2 {
				u = tc.freshURL
			}
			return site.DownloadPlan{
				Site:         site.X,
				ItemKey:      "x:dynamic:" + tc.statusID,
				TargetID:     tc.statusID,
				Kind:         "single_mp4",
				AuthorUID:    authorRestID,
				AuthorName:   "合成 X 创作者",
				Title:        "过期刷新测试",
				DurationSec:  2,
				VideoCodec:   "avc",
				QualityLabel: "720p",
				VideoURLs:    []string{u},
				Media:        site.XMediaTransport("TRACE-X-Test-UA", false),
			}, nil
		})
		tk, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: tc.statusID})
		if err != nil {
			t.Fatalf("EnqueueXWork HTTP %d expiry: %v", tc.code, err)
		}
		done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
		if done.Status != "completed" {
			t.Fatalf("HTTP %d expiry refresh status=%s err=%s", tc.code, done.Status, done.ErrorMessage)
		}
		if planner.callCount(tc.statusID) != 2 {
			t.Fatalf("HTTP %d expiry planner calls = %d, want 2 (1 initial + 1 refresh)", tc.code, planner.callCount(tc.statusID))
		}
		mu.Lock()
		gotRanges := append([]string(nil), (*tc.ranges)...)
		mu.Unlock()
		if len(gotRanges) == 0 || !strings.HasPrefix(gotRanges[0], "bytes=4096-") {
			t.Fatalf("HTTP %d expected Range resume from byte 4096 after refresh, got %v", tc.code, gotRanges)
		}
	}

	// 3. Persistent 403 refreshes at most ONCE (total 2 calls) and fails cleanly.
	const idPersist403 = "1000000000000000105"
	planner.setSitePlan(idPersist403, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:        site.X,
			TargetID:    idPersist403,
			Kind:        "single_mp4",
			AuthorUID:   authorRestID,
			AuthorName:  "合成 X 创作者",
			Title:       "持续 403 仅刷新一次",
			DurationSec: 2,
			VideoURLs:   []string{"https://video.twimg.com/ext_tw_video/1/pu/vid/always_403.mp4?token=" + expiredTok},
			Media:       site.XMediaTransport("TRACE-X-Test-UA", false),
		}, nil
	})
	tP403, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idPersist403})
	if err != nil {
		t.Fatalf("EnqueueXWork persistent 403: %v", err)
	}
	doneP403 := waitForTaskTerminal(t, mgr, tP403.TaskID, 10*time.Second)
	if doneP403.Status != "failed" {
		t.Fatalf("persistent 403 status=%s, want failed", doneP403.Status)
	}
	if planner.callCount(idPersist403) != 2 {
		t.Fatalf("persistent 403 planner calls = %d, want 2", planner.callCount(idPersist403))
	}

	// 4. Reject bad duration, no video track (audio-only), disguised HTML, disguised X JSON,
	// non-allowlisted host, and non-allowlisted redirect.
	rejectCases := []struct {
		name        string
		statusID    string
		videoURL    string
		durationSec int
	}{
		{"duration mismatch", "1000000000000000106", "https://video.twimg.com/ext_tw_video/1/pu/vid/ok_video.mp4", 120},
		{"no video track", "1000000000000000107", "https://video.twimg.com/ext_tw_video/1/pu/vid/audio_only.mp4", 2},
		{"disguised HTML", "1000000000000000108", "https://video.twimg.com/ext_tw_video/1/pu/vid/disguised_html.mp4", 2},
		{"disguised X JSON", "1000000000000000109", "https://video.twimg.com/ext_tw_video/1/pu/vid/disguised_json.mp4", 2},
		{"non-allowlisted host", "1000000000000000110", "https://evil.example/video.mp4", 2},
		{"non-allowlisted redirect", "1000000000000000111", "https://video.twimg.com/ext_tw_video/1/pu/vid/redirect_evil.mp4", 2},
	}
	for _, tc := range rejectCases {
		tc := tc
		planner.setSitePlan(tc.statusID, func(_ int) (site.DownloadPlan, error) {
			return site.DownloadPlan{
				Site:        site.X,
				TargetID:    tc.statusID,
				Kind:        "single_mp4",
				AuthorUID:   authorRestID,
				AuthorName:  "合成 X 创作者",
				Title:       tc.name,
				DurationSec: tc.durationSec,
				VideoURLs:   []string{tc.videoURL},
				Media:       dirtyTransport,
			}, nil
		})
		tk, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: tc.statusID})
		if err != nil {
			t.Fatalf("enqueue %s: %v", tc.name, err)
		}
		done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
		if done.Status != "failed" {
			t.Fatalf("%s: status=%s, want failed", tc.name, done.Status)
		}
	}

	// 5. HLS-only video (.m3u8 only, no progressive video/mp4): 0 HLS requests, saved partial with clear missing notice!
	const idHLS = "1000000000000000112"
	planner.setSitePlan(idHLS, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:        site.X,
			TargetID:    idHLS,
			Kind:        "single_mp4",
			AuthorUID:   authorRestID,
			AuthorName:  "合成 X 创作者",
			Title:       "仅分段流视频帖",
			Desc:        "这是一条只有 HLS 分段流的视频帖正文",
			PubTs:       1763800500,
			DurationSec: 30,
			VideoURLs:   []string{"https://video.twimg.com/ext_tw_video/1/pl/master.m3u8?tag=14&token=" + expiredTok},
			CoverURLs:   []string{"https://pbs.twimg.com/ext_tw_video_thumb/1000000000000000009/pu/img/cover01.jpg"},
			Media:       site.XMediaTransport("TRACE-X-Test-UA", false),
		}, nil
	})
	tHLS, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idHLS})
	if err != nil {
		t.Fatalf("EnqueueXWork HLS-only: %v", err)
	}
	doneHLS := waitForTaskTerminal(t, mgr, tHLS.TaskID, 10*time.Second)
	if doneHLS.Status != "partial" {
		t.Fatalf("HLS-only task status=%s err=%s, want partial", doneHLS.Status, doneHLS.ErrorMessage)
	}
	if hlsHits.Load() != 0 {
		t.Fatalf("HLS-only video must make 0 segment/playlist requests, got %d", hlsHits.Load())
	}
	metaHLS, ok, err := libStore.GetItem("x:dynamic:" + idHLS)
	if err != nil || !ok {
		t.Fatalf("GetItem(HLS-only): ok=%v err=%v", ok, err)
	}
	if metaHLS.Status != "partial" || len(metaHLS.Missing) != 1 || metaHLS.Missing[0].Reason != XHLSOnlyMissingReason {
		t.Fatalf("HLS-only manifest status/missing mismatch: status=%q missing=%+v", metaHLS.Status, metaHLS.Missing)
	}
	if dot := library.ComputeDotState(metaHLS); dot.Dot != "yellow" {
		t.Fatalf("HLS-only dot = %+v, want yellow", dot)
	}
	if _, err := os.Stat(filepath.Join(metaHLS.ItemDir, "cover.jpg")); err != nil {
		t.Fatalf("expected cover.jpg to still be saved for HLS-only video: %v", err)
	}

	// 6. Verify ZERO Cookie, ZERO Referer, ZERO Origin sent on any CDN request.
	mu.Lock()
	if len(seenCookies) > 0 {
		t.Fatalf("X CDN requests must never send Cookie, saw: %v", seenCookies)
	}
	if len(seenReferers) > 0 {
		t.Fatalf("X CDN requests must never send Referer, saw: %v", seenReferers)
	}
	if len(seenOrigins) > 0 {
		t.Fatalf("X CDN requests must never send Origin, saw: %v", seenOrigins)
	}
	mu.Unlock()

	// 7. Sentinel scan of item.json, library.db (+WAL), and task event logs: ZERO signed URLs or secrets.
	assertNoSentinelsInTreeAndDB(
		t,
		libStore.CacheDir(),
		dbPath,
		eventBuf.String(),
		[]string{expiredTok, freshTok, authTok, ct0Tok, kdtTok, "auth_token=", "ct0=", "kdt=", "disconnect_resume.mp4", "expired_403.mp4", "fresh_403.mp4", "master.m3u8"},
		[]string{"video.twimg.com"},
	)
}

func TestXMultiImageOrigFallbackGIFMixedThreadPartialForwardsAndNoMove(t *testing.T) {
	t.Parallel()
	jpegBytes := syntheticJPEGMini()
	pngBytes := syntheticPNGMini()
	webpBytes := syntheticWEBPMini()
	gifMP4Bytes := buildProgressiveWithoutElst(t, false, false, 0) // muted GIF MP4 (no audio track, video-only)
	mixedMP4Bytes := buildProgressiveWithoutElst(t, true, true, 0)

	const (
		authorRestID    = "1000000000000000011"
		forwarderRestID = "1000000000000000012"
		originRestID    = "1000000000000000013"
		gifTok          = "XGIFSignedToken001"
		mixTok          = "XMixSignedToken002"
		secretTok       = "XSecretCookieSentinel009"
	)

	var (
		mu          sync.Mutex
		img01Query  string
		legacyHits  atomic.Int32
		img02Reqs   []string
		missingReqs []string
		hlsMixedHit atomic.Int32
	)
	legacyPhoto := makeSyntheticJPEG(t, 344, 204, color.RGBA{G: 120, A: 255})

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if host == "" {
			host = strings.ToLower(r.URL.Host)
		}
		switch {
		case host == "pbs.twimg.com" && r.URL.Path == "/media/SynthImg01":
			mu.Lock()
			img01Query = r.URL.RawQuery
			mu.Unlock()
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(jpegBytes)))
			_, _ = w.Write(jpegBytes)

		case host == "pbs.twimg.com" && r.URL.Path == "/media/SynthImg02":
			mu.Lock()
			img02Reqs = append(img02Reqs, r.URL.RawQuery)
			mu.Unlock()
			// Serve PNG magic bytes under a ?format=jpg URL to verify magic-byte extension sniffing.
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(pngBytes)))
			_, _ = w.Write(pngBytes)

		case host == "pbs.twimg.com" && r.URL.Path == "/media/Legacy":
			if r.URL.Query().Get("name") != "large" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			legacyHits.Add(1)
			w.Header().Set("Content-Length", strconv.Itoa(len(legacyPhoto)))
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(legacyPhoto)
		case host == "pbs.twimg.com" && r.URL.Path == "/media/SynthImgMissing":
			mu.Lock()
			missingReqs = append(missingReqs, r.URL.RawQuery)
			mu.Unlock()
			w.WriteHeader(http.StatusNotFound)

		case host == "pbs.twimg.com" && r.URL.Path == "/tweet_video_thumb/SynthGif03.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(jpegBytes)))
			_, _ = w.Write(jpegBytes)

		case host == "pbs.twimg.com" && r.URL.Path == "/ext_tw_video_thumb/4/pu/img/cover04":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(webpBytes)))
			_, _ = w.Write(webpBytes)

		case host == "video.twimg.com" && r.URL.Path == "/tweet_video/SynthGif03.mp4":
			serveRangeBytes(w, r, gifMP4Bytes, "video/mp4", 0, nil)

		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/4/pu/vid/mixed04.mp4":
			serveRangeBytes(w, r, mixedMP4Bytes, "video/mp4", 0, nil)

		case host == "video.twimg.com" && strings.HasSuffix(r.URL.Path, ".m3u8"):
			hlsMixedHit.Add(1)
			w.WriteHeader(http.StatusOK)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, dbPath, eventBuf := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})

	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)
	strictTransport := site.XMediaTransport("TRACE-X-Test-UA", false)

	// Subtest A: 4-item mixed post (photo orig, photo orig with PNG magic, GIF MP4 + gif:true, mixed video MP4)
	// + long note_tweet text + author self-reply thread in the SAME item!
	const idMixed = "1000000000000000201"
	longNoteText := strings.Repeat("这是一段超过 280 字的 X 长帖（note_tweet）完整正文，包含多图、动图与混排视频。", 12)
	planner.setWorkPlan(idMixed, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:           site.X,
			ItemKey:        "x:dynamic:" + idMixed,
			Kind:           "dynamic",
			TargetID:       idMixed,
			CanonicalURL:   "https://x.com/synthetic_creator/status/" + idMixed,
			AuthorUID:      authorRestID,
			AuthorUniqueID: "synthetic_creator",
			AuthorName:     "合成创作者",
			Title:          "四项混排长帖与线程",
			Desc:           longNoteText,
			PubTs:          1763810100,
			Thread: []PlannedThreadPart{
				{ID: "1000000000000000202", PubTs: 1763810110, Text: "作者自回复线程第二段内容"},
				{ID: "1000000000000000203", PubTs: 1763810120, Text: "作者自回复线程第三段收尾"},
			},
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", Width: 1600, Height: 1200, ImageURLs: []string{"https://pbs.twimg.com/media/SynthImg01.jpg:large"}},
				{Index: 2, Kind: "image", Width: 1200, Height: 900, ImageURLs: []string{"https://pbs.twimg.com/media/SynthImg02.jpg"}},
				{Index: 3, Kind: "gif", Width: 480, Height: 360, ImageURLs: []string{"https://pbs.twimg.com/tweet_video_thumb/SynthGif03.jpg"}, VideoURLs: []string{"https://video.twimg.com/tweet_video/SynthGif03.mp4?token=" + gifTok}},
				{Index: 4, Kind: "video", Width: 1280, Height: 720, DurationSec: 2, Codec: "avc", QualityName: "720p", ImageURLs: []string{"https://pbs.twimg.com/ext_tw_video_thumb/4/pu/img/cover04"}, VideoURLs: []string{"https://video.twimg.com/ext_tw_video/4/pu/vid/mixed04.mp4?token=" + mixTok}},
			},
			Transport: strictTransport,
		}, nil
	})
	tMixed, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idMixed})
	if err != nil {
		t.Fatalf("EnqueueXWork mixed post: %v", err)
	}
	doneMixed := waitForTaskTerminal(t, mgr, tMixed.TaskID, 15*time.Second)
	if doneMixed.Status != "completed" {
		t.Fatalf("mixed post status=%s err=%s", doneMixed.Status, doneMixed.ErrorMessage)
	}

	mu.Lock()
	if img01Query != "format=jpg&name=orig" {
		t.Fatalf("page 1 image query = %q, want format=jpg&name=orig", img01Query)
	}
	// Originals only (2026-11-24): never request the recompressed name=large copy.
	if len(img02Reqs) != 1 || img02Reqs[0] != "format=jpg&name=orig" {
		t.Fatalf("page 2 expected a single name=orig request, got %v", img02Reqs)
	}
	mu.Unlock()

	metaMixed, ok, err := libStore.GetItem("x:dynamic:" + idMixed)
	if err != nil || !ok {
		t.Fatalf("GetItem(mixed): ok=%v err=%v", ok, err)
	}
	if metaMixed.Status != "complete" || metaMixed.Author.UniqueID != "synthetic_creator" {
		t.Fatalf("unexpected metaMixed status=%q uniqueId=%q", metaMixed.Status, metaMixed.Author.UniqueID)
	}
	if !strings.Contains(metaMixed.Text, longNoteText) ||
		!strings.Contains(metaMixed.Text, "作者自回复线程第二段内容") ||
		!strings.Contains(metaMixed.Text, "作者自回复线程第三段收尾") {
		t.Fatalf("long note_tweet or thread missing from metaMixed.Text: %q", metaMixed.Text)
	}
	if len(metaMixed.Thread) != 2 || metaMixed.Thread[0].ID != "1000000000000000202" || metaMixed.Thread[1].ID != "1000000000000000203" {
		t.Fatalf("unexpected persisted Thread: %+v", metaMixed.Thread)
	}
	if len(metaMixed.NotePages) != 4 {
		t.Fatalf("expected 4 ordered NotePages, got %d", len(metaMixed.NotePages))
	}
	if metaMixed.NotePages[0].Image != "images/01.jpg" ||
		metaMixed.NotePages[1].Image != "images/02.png" ||
		metaMixed.NotePages[2].Kind != "video" || !metaMixed.NotePages[2].GIF || metaMixed.NotePages[2].Video != "images/03.mp4" || metaMixed.NotePages[2].Cover != "images/03.jpg" ||
		metaMixed.NotePages[3].Kind != "video" || metaMixed.NotePages[3].GIF || metaMixed.NotePages[3].Video != "images/04.mp4" || metaMixed.NotePages[3].Cover != "images/04.webp" {
		t.Fatalf("unexpected mixed NotePages order/GIF/extensions: %+v", metaMixed.NotePages)
	}
	for _, rel := range []string{"images/01.jpg", "images/02.png", "images/03.jpg", "images/03.mp4", "images/04.webp", "images/04.mp4"} {
		if _, err := os.Stat(filepath.Join(metaMixed.ItemDir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected cached file %s: %v", rel, err)
		}
	}
	// Verify mixed video MP4 had tail-moov reordered to front.
	if sum4, err := InspectMP4File(filepath.Join(metaMixed.ItemDir, "images", "04.mp4")); err != nil || !sum4.MoovBeforeMdat {
		t.Fatalf("expected mixed images/04.mp4 moov-before-mdat, err=%v sum=%+v", err, sum4)
	}

	// Subtest B: Pure GIF post (1 GIF MP4, gif=true) -> dynamicType="draw", appears in "image" NOT "video".
	const idPureGIF = "1000000000000000204"
	planner.setSitePlan(idPureGIF, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.X,
			TargetID:   idPureGIF,
			Kind:       "image_note",
			AuthorUID:  authorRestID,
			AuthorName: "合成创作者",
			Title:      "纯 GIF 帖",
			PubTs:      1763810150,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "animated_gif", Width: 480, Height: 360, ImageURLs: []string{"https://pbs.twimg.com/tweet_video_thumb/SynthGif03.jpg"}, VideoURLs: []string{"https://video.twimg.com/tweet_video/SynthGif03.mp4"}},
			},
			Media: strictTransport,
		}, nil
	})
	tGIF, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idPureGIF})
	if err != nil {
		t.Fatalf("EnqueueXWork pure GIF: %v", err)
	}
	if doneGIF := waitForTaskTerminal(t, mgr, tGIF.TaskID, 10*time.Second); doneGIF.Status != "completed" {
		t.Fatalf("pure GIF status=%s err=%s", doneGIF.Status, doneGIF.ErrorMessage)
	}
	metaGIF, ok, err := libStore.GetItem("x:dynamic:" + idPureGIF)
	if err != nil || !ok || !metaGIF.NotePages[0].GIF || metaGIF.DynamicType != "draw" {
		t.Fatalf("unexpected pure GIF meta: ok=%v err=%v dt=%q pages=%+v", ok, err, metaGIF.DynamicType, metaGIF.NotePages)
	}

	// Subtest C: Single-file missing + mixed-media HLS-only item marks yellow partial dot without failing remaining images!
	const idPartial = "1000000000000000205"
	planner.setSitePlan(idPartial, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.X,
			TargetID:   idPartial,
			Kind:       "image_note",
			AuthorUID:  authorRestID,
			AuthorName: "合成创作者",
			Title:      "单文件缺失与混排 HLS 黄点测试",
			PubTs:      1763810200,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", ImageURLs: []string{"https://pbs.twimg.com/media/SynthImg01.jpg"}},
				{Index: 2, MediaRole: "image", ImageURLs: []string{"https://pbs.twimg.com/media/SynthImgMissing.jpg"}},
				{Index: 3, MediaRole: "video", ImageURLs: []string{"https://pbs.twimg.com/ext_tw_video_thumb/4/pu/img/cover04"}, VideoURLs: []string{"https://video.twimg.com/ext_tw_video/9/pl/mixed_only.m3u8"}},
			},
			Media: strictTransport,
		}, nil
	})
	tPartial, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idPartial})
	if err != nil {
		t.Fatalf("EnqueueXWork partial: %v", err)
	}
	donePartial := waitForTaskTerminal(t, mgr, tPartial.TaskID, 10*time.Second)
	if donePartial.Status != "partial" {
		t.Fatalf("partial task status=%s err=%s, want partial", donePartial.Status, donePartial.ErrorMessage)
	}
	mu.Lock()
	for _, q := range missingReqs {
		if strings.Contains(q, "name=large") || !strings.Contains(q, "name=orig") {
			mu.Unlock()
			t.Fatalf("missing original must not fall back to a compressed copy, requests=%v", missingReqs)
		}
	}
	if len(missingReqs) == 0 {
		mu.Unlock()
		t.Fatalf("missing original was never requested")
	}
	mu.Unlock()
	if hlsMixedHit.Load() != 0 {
		t.Fatalf("mixed HLS-only page must make 0 playlist requests, got %d", hlsMixedHit.Load())
	}
	metaPartial, ok, err := libStore.GetItem("x:dynamic:" + idPartial)
	if err != nil || !ok || metaPartial.Status != "partial" || len(metaPartial.Missing) != 2 {
		t.Fatalf("unexpected partial meta: ok=%v err=%v status=%q missing=%+v", ok, err, metaPartial.Status, metaPartial.Missing)
	}
	if dot := library.ComputeDotState(metaPartial); dot.Dot != "yellow" {
		t.Fatalf("expected yellow dot for partial item, got %+v", dot)
	}
	if _, err := os.Stat(filepath.Join(metaPartial.ItemDir, "images", "01.jpg")); err != nil {
		t.Fatalf("expected non-missing images/01.jpg to still be saved: %v", err)
	}
	if _, err := os.Stat(filepath.Join(metaPartial.ItemDir, "images", "03.webp")); err != nil {
		t.Fatalf("expected HLS video cover images/03.webp to still be saved: %v", err)
	}
	foundHLSNotice := false
	for _, mr := range metaPartial.Missing {
		if mr.Reason == XHLSOnlyMissingReason {
			foundHLSNotice = true
		}
	}
	if !foundHLSNotice {
		t.Fatalf("expected HLS missing reason %q in %+v", XHLSOnlyMissingReason, metaPartial.Missing)
	}

	// Subtest D: Retweet stored under forwarder's forwards/ with via + Origin, zero folder under original author,
	// and re-caching never moves existing directory.
	const idRetweet = "1000000000000000206"
	planner.setSitePlan(idRetweet, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:             site.X,
			TargetID:         idRetweet,
			Kind:             "image_note",
			AuthorUID:        forwarderRestID,
			AuthorName:       "转帖用户",
			Title:            "转帖外层",
			Desc:             "转帖外层",
			PubTs:            1763810300,
			IsForward:        true,
			OriginID:         "1000000000000000901",
			OriginAuthorUID:  originRestID,
			OriginAuthorName: "原推作者",
			OriginText:       "原推完整正文 auth_token=" + secretTok,
			Images: []site.MediaImageAsset{
				{Index: 1, MediaRole: "image", FromOrigin: true, ImageURLs: []string{"https://pbs.twimg.com/media/SynthImg01.jpg"}},
			},
			Media: strictTransport,
		}, nil
	})
	tRT, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idRetweet})
	if err != nil {
		t.Fatalf("EnqueueXWork retweet: %v", err)
	}
	if doneRT := waitForTaskTerminal(t, mgr, tRT.TaskID, 10*time.Second); doneRT.Status != "completed" {
		t.Fatalf("retweet status=%s err=%s", doneRT.Status, doneRT.ErrorMessage)
	}
	metaRT, ok, err := libStore.GetItem("x:dynamic:" + idRetweet)
	if err != nil || !ok {
		t.Fatalf("GetItem(retweet): ok=%v err=%v", ok, err)
	}
	wantRTDir := filepath.Join(libStore.CacheDir(), "x", forwarderRestID, "forwards", idRetweet)
	if filepath.Clean(metaRT.ItemDir) != filepath.Clean(wantRTDir) {
		t.Fatalf("retweet ItemDir=%q, want %q", metaRT.ItemDir, wantRTDir)
	}
	if metaRT.Via == nil || metaRT.Via.Reason != library.ViaForward || metaRT.Via.Site != "x" || metaRT.Via.UID != forwarderRestID {
		t.Fatalf("unexpected retweet Via: %+v", metaRT.Via)
	}
	if _, err := os.Stat(filepath.Join(libStore.CacheDir(), "x", originRestID)); !os.IsNotExist(err) {
		t.Fatalf("original author folder must not be created for X retweet: err=%v", err)
	}

	// Subtest E: Quote post with unavailable/deleted origin still saves outer post cleanly under forwarder's forwards/.
	const idQuoteDeleted = "1000000000000000207"
	planner.setSitePlan(idQuoteDeleted, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:                    site.X,
			TargetID:                idQuoteDeleted,
			Kind:                    "dynamic",
			AuthorUID:               forwarderRestID,
			AuthorName:              "转帖用户",
			Title:                   "引用已删原帖",
			Desc:                    "外层引用评论完整保留",
			PubTs:                   1763810400,
			IsForward:               true,
			OriginID:                "1000000000000000902",
			OriginUnavailable:       true,
			OriginUnavailableReason: "原帖已被作者删除",
			Media:                   strictTransport,
		}, nil
	})
	tQD, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idQuoteDeleted})
	if err != nil {
		t.Fatalf("EnqueueXWork quote deleted origin: %v", err)
	}
	if doneQD := waitForTaskTerminal(t, mgr, tQD.TaskID, 10*time.Second); doneQD.Status != "completed" {
		t.Fatalf("quote deleted origin status=%s err=%s", doneQD.Status, doneQD.ErrorMessage)
	}
	metaQD, ok, err := libStore.GetItem("x:dynamic:" + idQuoteDeleted)
	if err != nil || !ok || metaQD.Origin == nil || !metaQD.Origin.Unavailable || metaQD.Origin.UnavailableReason != "原帖已被作者删除" {
		t.Fatalf("unexpected quote deleted origin meta: ok=%v err=%v origin=%+v", ok, err, metaQD.Origin)
	}
	wantQDDir := filepath.Join(libStore.CacheDir(), "x", forwarderRestID, "forwards", idQuoteDeleted)
	if filepath.Clean(metaQD.ItemDir) != filepath.Clean(wantQDDir) {
		t.Fatalf("quote ItemDir=%q, want %q", metaQD.ItemDir, wantQDDir)
	}

	// Re-caching an already-cached retweet without IsForward must NOT move its directory or strip Via.
	planner.setSitePlan(idRetweet, func(_ int) (site.DownloadPlan, error) {
		return site.DownloadPlan{
			Site:       site.X,
			TargetID:   idRetweet,
			Kind:       "image_note",
			AuthorUID:  originRestID,
			AuthorName: "原推作者",
			Title:      "重缓存不移动",
			PubTs:      1763810300,
			IsForward:  false,
			Images:     []site.MediaImageAsset{{Index: 1, MediaRole: "image", ImageURLs: []string{"https://pbs.twimg.com/media/SynthImg01.jpg"}}},
			Media:      strictTransport,
		}, nil
	})
	tRecache, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idRetweet})
	if err != nil {
		t.Fatalf("re-enqueue retweet: %v", err)
	}
	if doneRecache := waitForTaskTerminal(t, mgr, tRecache.TaskID, 10*time.Second); doneRecache.Status != "completed" {
		t.Fatalf("recache status=%s err=%s", doneRecache.Status, doneRecache.ErrorMessage)
	}
	metaRecache, _, err := libStore.GetItem("x:dynamic:" + idRetweet)
	testutil.NoError(t, err)
	if filepath.Clean(metaRecache.ItemDir) != filepath.Clean(wantRTDir) || metaRecache.Via == nil || metaRecache.Via.UID != forwarderRestID {
		t.Fatalf("re-caching moved directory or altered via: dir=%q via=%+v", metaRecache.ItemDir, metaRecache.Via)
	}

	// RebuildIndex + media library filters ("image", "video", "forward") + CountCachedWorks.
	if rep, err := libStore.RebuildIndex(); err != nil || rep.Indexed != 5 {
		t.Fatalf("RebuildIndex = %+v err=%v, want Indexed=5", rep, err)
	}
	imgItems, err := libStore.ListItems(library.FeedFilter{Site: "x", Kind: "image", ExcludeForward: true, Limit: 20})
	if err != nil || len(imgItems) != 3 {
		t.Fatalf("x image filter = %d (%+v) err=%v, want 3 (mixed + pure GIF + partial)", len(imgItems), imgItems, err)
	}
	vidItems, err := libStore.ListItems(library.FeedFilter{Site: "x", Kind: "video", ExcludeForward: true, Limit: 20})
	if err != nil || len(vidItems) != 2 {
		t.Fatalf("x video filter = %d (%+v) err=%v, want 2 (mixed + partial video page; pure GIF excluded)", len(vidItems), vidItems, err)
	}
	fwdItems, err := libStore.ListItems(library.FeedFilter{Site: "x", Kind: "forward", Limit: 20})
	if err != nil || len(fwdItems) != 2 {
		t.Fatalf("x forward filter = %d (%+v) err=%v, want 2 (retweet + quote)", len(fwdItems), fwdItems, err)
	}
	counts, err := libStore.CountCachedWorks([]library.AuthorRef{
		{Site: "x", UID: authorRestID},
		{Site: "x", UID: forwarderRestID},
		{Site: "x", UID: originRestID},
	})
	if err != nil {
		t.Fatalf("CountCachedWorks: %v", err)
	}
	if counts["x:"+authorRestID] != 3 || counts["x:"+forwarderRestID] != 2 || counts["x:"+originRestID] != 0 {
		t.Fatalf("CountCachedWorks = %+v, want author=3 forwarder=2 origin=0", counts)
	}

	for i, tc := range []struct {
		width    int
		original bool
		want     string
	}{{344, true, "completed"}, {688, true, "partial"}, {344, false, "partial"}} {
		id := "100000000000001000" + strconv.Itoa(i)
		planner.setSitePlan(id, func(int) (site.DownloadPlan, error) {
			return site.DownloadPlan{
				Site: site.X, TargetID: id, Kind: "image_note", AuthorUID: authorRestID, Media: strictTransport,
				Images: []site.MediaImageAsset{{
					Index: 1, MediaRole: "image", Width: tc.width, Height: 204, OriginalSize: tc.original,
					ImageURLs: []string{"https://pbs.twimg.com/media/Legacy.jpg"},
				}},
			}, nil
		})
		task, err := mgr.EnqueueXWork(t.Context(), XWorkEnqueueRequest{TargetID: id})
		if err != nil {
			t.Fatal(err)
		}
		got := waitForTaskTerminal(t, mgr, task.TaskID, 10*time.Second)
		if got.Status != tc.want {
			t.Fatalf("%+v: %s %s", tc, got.Status, got.ErrorMessage)
		}
	}
	if legacyHits.Load() != 2 {
		t.Fatalf("legacy requests: %d", legacyHits.Load())
	}
	// Zero signed-URL or cookie sentinels persisted anywhere.
	assertNoSentinelsInTreeAndDB(
		t,
		libStore.CacheDir(),
		dbPath,
		eventBuf.String(),
		[]string{gifTok, mixTok, secretTok, "auth_token=", "SynthGif03.mp4", "mixed04.mp4", "mixed_only.m3u8"},
		[]string{"video.twimg.com"},
	)
}

func TestXCircuitBreakerIsolatesXOnly(t *testing.T) {
	t.Parallel()
	mp4Bytes := buildProgressiveWithoutElst(t, true, false, 0)
	douyinStarted := make(chan struct{}, 1)
	douyinRelease := make(chan struct{})

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/rate_limited.mp4":
			w.WriteHeader(http.StatusTooManyRequests) // 429 -> ErrKindRateLimited
		case "/douyin/ok.mp4":
			select {
			case douyinStarted <- struct{}{}:
			default:
			}
			<-douyinRelease
			serveRangeBytes(w, r, mp4Bytes, "video/mp4", 0, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, _, srv, _, _ := setupDouyinDownloadTestEnv(t, handler, 2)
	xPlanner := newFakeXSitePlanner()
	dyPlanner := newFakeDouyinWorkPlanner()
	mgr.RegisterWorkPlanner(xPlanner)
	mgr.RegisterWorkPlanner(dyPlanner)

	xLocal := site.XMediaTransport("TRACE-X-Test-UA", true)
	dyLocal := site.DouyinVODTransport("TRACE-Test-UA", true)

	const dyID = "7400000000000000201"
	const dyUID = "MS4wLjABAAAA_test_douyin_x_iso_001"
	dyPlanner.setPlan(dyID, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:        site.Douyin,
			Kind:        "video",
			TargetID:    dyID,
			AuthorUID:   dyUID,
			AuthorName:  "抖音并发作者",
			Title:       "X 熔断不影响抖音",
			DurationSec: 2,
			VideoURLs:   []string{srv.URL + "/douyin/ok.mp4"},
			Transport:   dyLocal,
		}, nil
	})
	tDouyin, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: dyID})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork: %v", err)
	}
	select {
	case <-douyinStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Douyin task to start")
	}

	const xID1 = "1000000000000000301"
	const xID2 = "1000000000000000302"
	for _, id := range []string{xID1, xID2} {
		id := id
		xPlanner.setSitePlan(id, func(_ int) (site.DownloadPlan, error) {
			return site.DownloadPlan{
				Site:        site.X,
				TargetID:    id,
				Kind:        "single_mp4",
				AuthorUID:   "1000000000000000001",
				AuthorName:  "合成 X 创作者",
				Title:       "限流触发 " + id,
				DurationSec: 2,
				VideoURLs:   []string{srv.URL + "/x/rate_limited.mp4"},
				Media:       xLocal,
			}, nil
		})
	}
	tX1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: xID1})
	if err != nil {
		t.Fatalf("EnqueueXWork x1: %v", err)
	}
	tX2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: xID2})
	if err != nil {
		t.Fatalf("EnqueueXWork x2: %v", err)
	}

	doneX1 := waitForTaskTerminal(t, mgr, tX1.TaskID, 10*time.Second)
	doneX2 := waitForTaskTerminal(t, mgr, tX2.TaskID, 10*time.Second)
	if doneX1.Status != "paused" || doneX1.PauseReason != site.ErrKindRiskControl || doneX1.ErrorKind != site.ErrKindRateLimited {
		t.Fatalf("x1 status=%q pauseReason=%q errKind=%q, want paused/risk_control/rate_limited", doneX1.Status, doneX1.PauseReason, doneX1.ErrorKind)
	}
	if doneX2.Status != "paused" || doneX2.PauseReason != site.ErrKindRiskControl {
		t.Fatalf("x2 status=%q pauseReason=%q, want paused/risk_control", doneX2.Status, doneX2.PauseReason)
	}
	if xPlanner.reportedCount() == 0 {
		t.Fatal("expected X rate_limited error to be reported to X planner")
	}

	// Release Douyin task and confirm it completes unaffected by X's circuit breaker.
	close(douyinRelease)
	doneDY := waitForTaskTerminal(t, mgr, tDouyin.TaskID, 10*time.Second)
	if doneDY.Status != "completed" {
		t.Fatalf("Douyin task affected by X circuit breaker: status=%q pauseReason=%q err=%q", doneDY.Status, doneDY.PauseReason, doneDY.ErrorMessage)
	}
}

func TestXQuoteTypeLabelReplyContextThreadPartOriginAndNestedOrigin(t *testing.T) {
	t.Parallel()
	mp4Bytes := buildProgressiveWithoutElst(t, true, false, 0)
	pngBytes := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xDE, 0x00, 0x00, 0x00, 0x0C, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xD7, 0x63, 0xF8, 0xCF, 0xC0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xDD, 0x8D,
		0xB0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E,
		0x44, 0xAE, 0x42, 0x60, 0x82,
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/quote_vid.mp4":
			serveRangeBytes(w, r, mp4Bytes, "video/mp4", 0, nil)
		case "/x/quote_cover.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, handler, 2)
	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)
	localTransport := site.XMediaTransport("TRACE-X-Test-UA", true)

	const (
		authorUID = "1000000000000000071"
		quoteID   = "1000000000000000701"
		rtID      = "1000000000000000702"
		vidQtID   = "1000000000000000703"
	)

	// 1. Quote post with reply context, nested depth-1 origin, and thread-part embedded origin.
	planner.setWorkPlan(quoteID, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:                 site.X,
			ItemKey:              "x:dynamic:" + quoteID,
			Kind:                 "dynamic",
			TargetID:             quoteID,
			AuthorUID:            authorUID,
			AuthorUniqueID:       "quote_author",
			AuthorName:           "引用作者",
			Title:                "引用帖标题",
			Desc:                 "引用帖外层正文",
			PubTs:                1763820100,
			IsForward:            true,
			IsQuote:              true,
			InReplyTo:            &site.ReplyTarget{StatusID: "1000000000000000600", UserID: "1000000000000000060", ScreenName: "parent_handle"},
			OriginID:             "1000000000000000610",
			OriginAuthorUID:      "1000000000000000061",
			OriginAuthorUniqueID: "mid_quoted",
			OriginAuthorName:     "中层被引作者",
			OriginText:           "中层被引正文",
			OriginOrigin: &site.NestedOriginSummary{
				Site:           site.X,
				ID:             "1000000000000000611",
				AuthorUID:      "1000000000000000062",
				AuthorUniqueID: "inner_quoted",
				AuthorName:     "内层被引作者",
				Text:           "内层被引正文",
			},
			Thread: []PlannedThreadPart{
				{ID: quoteID, PubTs: 1763820100, Text: "引用帖外层正文"},
				{
					ID:    "1000000000000000704",
					PubTs: 1763820120,
					Text:  "线程第二条附带引用",
					Origin: &PlannedOrigin{
						Site:           site.X,
						ID:             "1000000000000000620",
						AuthorUID:      "1000000000000000063",
						AuthorUniqueID: "thread_ref",
						AuthorName:     "线程引用作者",
						Text:           "线程节点引用内容",
					},
				},
			},
			Transport: localTransport,
		}, nil
	})
	tq, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: quoteID})
	if err != nil {
		t.Fatalf("EnqueueXWork quote: %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tq.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("quote task status=%s err=%s", done.Status, done.ErrorMessage)
	}
	metaQ, ok, err := libStore.GetItem("x:dynamic:" + quoteID)
	if err != nil || !ok {
		t.Fatalf("GetItem(quote): ok=%v err=%v", ok, err)
	}
	if metaQ.DynamicType != "forward" || metaQ.TypeLabel != "引用帖子" {
		t.Fatalf("quote DynamicType=%q TypeLabel=%q, want forward / 引用帖子", metaQ.DynamicType, metaQ.TypeLabel)
	}
	if metaQ.InReplyTo == nil || metaQ.InReplyTo.ScreenName != "parent_handle" || metaQ.InReplyTo.StatusID != "1000000000000000600" {
		t.Fatalf("quote InReplyTo = %+v", metaQ.InReplyTo)
	}
	if metaQ.Origin == nil || metaQ.Origin.Origin == nil || metaQ.Origin.Origin.ID != "1000000000000000611" || metaQ.Origin.Origin.Author.UniqueID != "inner_quoted" {
		t.Fatalf("quote nested Origin.Origin = %+v", metaQ.Origin)
	}
	if len(metaQ.Thread) != 2 || metaQ.Thread[1].Origin == nil || metaQ.Thread[1].Origin.ID != "1000000000000000620" {
		t.Fatalf("quote Thread[1].Origin = %+v", metaQ.Thread)
	}

	// 2. Pure retweet gets TypeLabel = "转发帖子" (not "引用帖子").
	planner.setWorkPlan(rtID, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:             site.X,
			ItemKey:          "x:dynamic:" + rtID,
			Kind:             "dynamic",
			TargetID:         rtID,
			AuthorUID:        authorUID,
			AuthorName:       "引用作者",
			Desc:             "RT @mid_quoted: 中层被引正文",
			PubTs:            1763820200,
			IsForward:        true,
			IsQuote:          false,
			OriginID:         "1000000000000000610",
			OriginAuthorUID:  "1000000000000000061",
			OriginAuthorName: "中层被引作者",
			OriginText:       "中层被引正文",
			Transport:        localTransport,
		}, nil
	})
	trt, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: rtID})
	if err != nil {
		t.Fatalf("EnqueueXWork retweet: %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, trt.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("rt task status=%s err=%s", done.Status, done.ErrorMessage)
	}
	metaRT, ok, err := libStore.GetItem("x:dynamic:" + rtID)
	if err != nil || !ok || metaRT.DynamicType != "forward" || metaRT.TypeLabel != "转发帖子" {
		t.Fatalf("pure retweet meta = ok:%v err:%v dt:%q label:%q, want forward / 转发帖子", ok, err, metaRT.DynamicType, metaRT.TypeLabel)
	}

	// 3. Single-video quote post also gets TypeLabel = "引用帖子" and persists InReplyTo.
	planner.setWorkPlan(vidQtID, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:             site.X,
			ItemKey:          "x:dynamic:" + vidQtID,
			Kind:             "dynamic",
			TargetID:         vidQtID,
			AuthorUID:        authorUID,
			AuthorName:       "引用作者",
			Title:            "单视频引用帖",
			Desc:             "单视频引用帖",
			PubTs:            1763820300,
			DurationSec:      2,
			IsForward:        true,
			IsQuote:          true,
			InReplyTo:        &site.ReplyTarget{StatusID: "1000000000000000605", ScreenName: "vid_parent"},
			OriginID:         "1000000000000000615",
			OriginAuthorUID:  "1000000000000000061",
			OriginAuthorName: "中层被引作者",
			OriginText:       "原帖文案",
			VideoURLs:        []string{srv.URL + "/x/quote_vid.mp4"},
			CoverURLs:        []string{srv.URL + "/x/quote_cover.png"},
			Transport:        localTransport,
		}, nil
	})
	tvq, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: vidQtID})
	if err != nil {
		t.Fatalf("EnqueueXWork video quote: %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tvq.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("video quote status=%s err=%s", done.Status, done.ErrorMessage)
	}
	metaVQ, ok, err := libStore.GetItem("x:dynamic:" + vidQtID)
	if err != nil || !ok || metaVQ.TypeLabel != "引用帖子" || metaVQ.InReplyTo == nil || metaVQ.InReplyTo.ScreenName != "vid_parent" {
		t.Fatalf("video quote meta mismatch: ok=%v err=%v label=%q inReplyTo=%+v", ok, err, metaVQ.TypeLabel, metaVQ.InReplyTo)
	}
}

func TestXMonotonicOriginProtectionNestedAndThreadPartOrigins(t *testing.T) {
	t.Parallel()
	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}), 2)
	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)
	localTransport := site.XMediaTransport("TRACE-X-Test-UA", true)

	const (
		authorUID = "1000000000000000081"
		targetID  = "1000000000000000801"
	)

	// 1. Initial cache with healthy outer Origin + nested Origin.Origin + two Thread parts with Origins.
	phase := 1
	planner.setWorkPlan(targetID, func(_ int) (WorkDownloadPlan, error) {
		switch phase {
		case 1:
			return WorkDownloadPlan{
				Site:                 site.X,
				ItemKey:              "x:dynamic:" + targetID,
				Kind:                 "dynamic",
				TargetID:             targetID,
				AuthorUID:            authorUID,
				AuthorUniqueID:       "mono_author",
				AuthorName:           "单调保护作者",
				Title:                "主帖正文",
				Desc:                 "主帖正文",
				PubTs:                1763830000,
				IsForward:            true,
				IsQuote:              true,
				OriginID:             "1000000000000000810",
				OriginAuthorUID:      "1000000000000000082",
				OriginAuthorUniqueID: "outer_orig",
				OriginAuthorName:     "外层原帖作者",
				OriginText:           "外层原帖有效正文",
				OriginOrigin: &site.NestedOriginSummary{
					ID:             "1000000000000000811",
					AuthorUID:      "1000000000000000083",
					AuthorUniqueID: "inner_orig",
					AuthorName:     "内层原帖作者",
					Text:           "内层原帖有效归档",
				},
				Thread: []PlannedThreadPart{
					{ID: targetID, PubTs: 1763830000, Text: "主帖正文"},
					{
						ID:    "1000000000000000802",
						PubTs: 1763830010,
						Text:  "续帖一",
						Origin: &PlannedOrigin{
							ID:             "1000000000000000820",
							AuthorUID:      "1000000000000000084",
							AuthorUniqueID: "t1_orig",
							AuthorName:     "线程一被引作者",
							Text:           "线程一有效引用正文",
							Origin: &site.NestedOriginSummary{
								ID:         "1000000000000000821",
								AuthorName: "线程一内层作者",
								Text:       "线程一内层有效归档",
							},
						},
					},
					{
						ID:    "1000000000000000803",
						PubTs: 1763830020,
						Text:  "续帖二",
						Origin: &PlannedOrigin{
							ID:             "1000000000000000830",
							AuthorUID:      "1000000000000000085",
							AuthorUniqueID: "t2_orig",
							AuthorName:     "线程二被引作者",
							Text:           "线程二有效引用正文",
							Origin: &site.NestedOriginSummary{
								ID:         "1000000000000000831",
								AuthorName: "线程二内层作者",
								Text:       "线程二内层有效归档",
							},
						},
					},
				},
				Transport: localTransport,
			}, nil
		default:
			// Phase 2 (safe re-cache) & Phase 3 (forceOverwrite): remote inner/thread origins became Unavailable!
			return WorkDownloadPlan{
				Site:                 site.X,
				ItemKey:              "x:dynamic:" + targetID,
				Kind:                 "dynamic",
				TargetID:             targetID,
				AuthorUID:            authorUID,
				AuthorUniqueID:       "mono_author",
				AuthorName:           "单调保护作者",
				Title:                "主帖正文",
				Desc:                 "主帖正文",
				PubTs:                1763830000,
				IsForward:            true,
				IsQuote:              true,
				OriginID:             "1000000000000000810",
				OriginAuthorUID:      "1000000000000000082",
				OriginAuthorUniqueID: "outer_orig",
				OriginAuthorName:     "外层原帖作者",
				OriginText:           "外层原帖有效正文",
				OriginOrigin: &site.NestedOriginSummary{
					ID:                "1000000000000000811",
					Unavailable:       true,
					UnavailableReason: "原帖已被删除",
				},
				Thread: []PlannedThreadPart{
					{ID: targetID, PubTs: 1763830000, Text: "主帖正文"},
					{
						ID:    "1000000000000000802",
						PubTs: 1763830010,
						Text:  "续帖一",
						Origin: &PlannedOrigin{
							ID:                "1000000000000000820",
							Unavailable:       true,
							UnavailableReason: "原帖受保护",
						},
					},
					{
						ID:    "1000000000000000803",
						PubTs: 1763830020,
						Text:  "续帖二",
						Origin: &PlannedOrigin{
							ID:             "1000000000000000830",
							AuthorUID:      "1000000000000000085",
							AuthorUniqueID: "t2_orig",
							AuthorName:     "线程二被引作者",
							Text:           "线程二有效引用正文",
							Origin: &site.NestedOriginSummary{
								ID:                "1000000000000000831",
								Unavailable:       true,
								UnavailableReason: "内层原帖已删除",
							},
						},
					},
				},
				ForceOverwrite: phase == 3,
				Transport:      localTransport,
			}, nil
		}
	})

	t1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: targetID})
	if err != nil {
		t.Fatalf("EnqueueXWork phase 1: %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("phase 1 status=%s err=%s", done.Status, done.ErrorMessage)
	}

	// 2. Safe re-cache (non-conflict, non-force): MUST monotonically preserve local Origin.Origin,
	// Thread[1].Origin (+ its nested Origin), and Thread[2].Origin.Origin!
	phase = 2
	t2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: targetID})
	if err != nil {
		t.Fatalf("EnqueueXWork phase 2: %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, t2.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("phase 2 status=%s err=%s", done.Status, done.ErrorMessage)
	}
	meta2, ok, err := libStore.GetItem("x:dynamic:" + targetID)
	if err != nil || !ok {
		t.Fatalf("GetItem after phase 2: ok=%v err=%v", ok, err)
	}
	if meta2.Origin == nil || meta2.Origin.Unavailable || meta2.Origin.Origin == nil || meta2.Origin.Origin.Unavailable || meta2.Origin.Origin.Text != "内层原帖有效归档" {
		t.Fatalf("DEC-076 violation: safe re-cache overwrote valid local Origin.Origin: %+v", meta2.Origin)
	}
	if len(meta2.Thread) != 3 {
		t.Fatalf("phase 2 thread len = %d, want 3", len(meta2.Thread))
	}
	if meta2.Thread[1].Origin == nil || meta2.Thread[1].Origin.Unavailable || meta2.Thread[1].Origin.Text != "线程一有效引用正文" ||
		meta2.Thread[1].Origin.Origin == nil || meta2.Thread[1].Origin.Origin.Text != "线程一内层有效归档" {
		t.Fatalf("DEC-076 violation: safe re-cache overwrote valid local Thread[1].Origin: %+v", meta2.Thread[1].Origin)
	}
	if meta2.Thread[2].Origin == nil || meta2.Thread[2].Origin.Unavailable ||
		meta2.Thread[2].Origin.Origin == nil || meta2.Thread[2].Origin.Origin.Unavailable || meta2.Thread[2].Origin.Origin.Text != "线程二内层有效归档" {
		t.Fatalf("DEC-076 violation: safe re-cache overwrote valid local Thread[2].Origin.Origin: %+v", meta2.Thread[2].Origin)
	}

	// 3. Explicit ForceOverwrite respects remote state.
	phase = 3
	t3, err := mgr.EnqueueXWork(WithForceOverwrite(context.Background()), XWorkEnqueueRequest{TargetID: targetID})
	if err != nil {
		t.Fatalf("EnqueueXWork phase 3: %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, t3.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("phase 3 status=%s err=%s", done.Status, done.ErrorMessage)
	}
	meta3, ok, err := libStore.GetItem("x:dynamic:" + targetID)
	if err != nil || !ok {
		t.Fatalf("GetItem after phase 3: ok=%v err=%v", ok, err)
	}
	if meta3.Origin == nil || meta3.Origin.Origin == nil || !meta3.Origin.Origin.Unavailable {
		t.Fatalf("ForceOverwrite should allow remote Unavailable Origin.Origin: %+v", meta3.Origin)
	}
	if len(meta3.Thread) != 3 || meta3.Thread[1].Origin == nil || !meta3.Thread[1].Origin.Unavailable {
		t.Fatalf("ForceOverwrite should allow remote Unavailable Thread[1].Origin: %+v", meta3.Thread)
	}
}

func TestXNestedOriginMediaDownloadPersistenceAndPreservation(t *testing.T) {
	t.Parallel()
	mp4Bytes := buildProgressiveWithoutElst(t, true, false, 0)
	jpegBytes := syntheticJPEGMini()
	pngBytes := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xDE, 0x00, 0x00, 0x00, 0x0C, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xD7, 0x63, 0xF8, 0xCF, 0xC0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xDD, 0x8D,
		0xB0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E,
		0x44, 0xAE, 0x42, 0x60, 0x82,
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/mid.jpg", "/x/inner.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpegBytes)
		case "/x/cover.png", "/x/gif_cover.png", "/x/vid_cover.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/x/gif.mp4", "/x/mixed_vid.mp4", "/x/single_nested.mp4":
			serveRangeBytes(w, r, mp4Bytes, "video/mp4", 0, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, handler, 2)
	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)
	localTransport := site.XMediaTransport("TRACE-X-Test-UA", true)

	const (
		rtAuthorUID = "1000000000000000091"
		mixedID     = "1000000000000000901"
		bothID      = "1000000000000000902"
		singleVidID = "1000000000000000903"
	)

	// A. RT -> Quote (text only) -> Nested Quote with image + GIF + mixed video.
	planner.setWorkPlan(mixedID, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:                 site.X,
			ItemKey:              "x:dynamic:" + mixedID,
			Kind:                 "dynamic",
			TargetID:             mixedID,
			AuthorUID:            rtAuthorUID,
			AuthorUniqueID:       "rt_user",
			AuthorName:           "转推用户",
			Title:                "RT @mid_user: 评语",
			Desc:                 "RT @mid_user: 评语",
			PubTs:                1763840000,
			IsForward:            true,
			OriginID:             "1000000000000000910",
			OriginAuthorUID:      "1000000000000000092",
			OriginAuthorUniqueID: "mid_user",
			OriginAuthorName:     "中层引用者",
			OriginText:           "中层纯文字评论",
			OriginOrigin: &site.NestedOriginSummary{
				Site:           site.X,
				ID:             "1000000000000000911",
				AuthorUID:      "1000000000000000093",
				AuthorUniqueID: "inner_user",
				AuthorName:     "最内层作者",
				Text:           "最内层混排媒体",
			},
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "3_in1", FromOrigin: true, FromNestedOrigin: true, ImageURLs: []string{srv.URL + "/x/inner.jpg"}},
				{Index: 2, Kind: "gif", MediaID: "16_in2", FromOrigin: true, FromNestedOrigin: true, ImageURLs: []string{srv.URL + "/x/gif_cover.png"}, VideoURLs: []string{srv.URL + "/x/gif.mp4"}},
				{Index: 3, Kind: "video", MediaID: "7_in3", FromOrigin: true, FromNestedOrigin: true, ImageURLs: []string{srv.URL + "/x/vid_cover.png"}, VideoURLs: []string{srv.URL + "/x/mixed_vid.mp4"}},
			},
			Transport: localTransport,
		}, nil
	})
	tA, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: mixedID})
	if err != nil {
		t.Fatalf("EnqueueXWork(mixed): %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tA.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("mixed status=%s err=%s", done.Status, done.ErrorMessage)
	}
	metaA, ok, err := libStore.GetItem("x:dynamic:" + mixedID)
	if err != nil || !ok || metaA.Version != 1 || len(metaA.NotePages) != 3 {
		t.Fatalf("metaA mismatch: ok=%v err=%v ver=%d pages=%+v", ok, err, metaA.Version, metaA.NotePages)
	}
	for i, np := range metaA.NotePages {
		if !np.FromOrigin || !np.FromNestedOrigin {
			t.Fatalf("metaA.NotePages[%d] missing FromOrigin/FromNestedOrigin: %+v", i, np)
		}
	}
	if len(metaA.Media) < 5 {
		t.Fatalf("metaA.Media count = %d, want >= 5", len(metaA.Media))
	}
	for i, mf := range metaA.Media {
		if !mf.FromOrigin || !mf.FromNestedOrigin {
			t.Fatalf("metaA.Media[%d] missing FromOrigin/FromNestedOrigin: %+v", i, mf)
		}
	}

	// B. RT -> Quote with media on BOTH middle (FromOrigin=true, FromNestedOrigin=false) and inner (true/true),
	// followed by a pure-deletion safe re-cache when the inner quote disappears.
	bothPhase := 1
	planner.setWorkPlan(bothID, func(_ int) (WorkDownloadPlan, error) {
		p := WorkDownloadPlan{
			Site:                 site.X,
			ItemKey:              "x:dynamic:" + bothID,
			Kind:                 "dynamic",
			TargetID:             bothID,
			AuthorUID:            rtAuthorUID,
			AuthorUniqueID:       "rt_user",
			AuthorName:           "转推用户",
			Title:                "RT @mid_user: 双层带图",
			Desc:                 "RT @mid_user: 双层带图",
			PubTs:                1763840100,
			IsForward:            true,
			OriginID:             "1000000000000000920",
			OriginAuthorUID:      "1000000000000000092",
			OriginAuthorUniqueID: "mid_user",
			OriginAuthorName:     "中层引用者",
			OriginText:           "中层带图正文",
			Transport:            localTransport,
		}
		if bothPhase == 1 {
			p.OriginOrigin = &site.NestedOriginSummary{
				Site: site.X, ID: "1000000000000000921",
				AuthorUID: "1000000000000000093", AuthorUniqueID: "inner_user", AuthorName: "内层作者", Text: "内层带图正文",
			}
			p.Pages = []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "3_mid1", FromOrigin: true, FromNestedOrigin: false, ImageURLs: []string{srv.URL + "/x/mid.jpg"}},
				{Index: 2, Kind: "image", MediaID: "3_in2", FromOrigin: true, FromNestedOrigin: true, ImageURLs: []string{srv.URL + "/x/inner.jpg"}},
			}
		} else {
			p.OriginOrigin = &site.NestedOriginSummary{
				Site: site.X, ID: "1000000000000000921", Unavailable: true, UnavailableReason: "该帖子已被删除",
			}
			p.Pages = []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "3_mid1", FromOrigin: true, FromNestedOrigin: false, ImageURLs: []string{srv.URL + "/x/mid.jpg"}},
			}
		}
		return p, nil
	})
	tB1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: bothID})
	if err != nil {
		t.Fatalf("EnqueueXWork(both phase 1): %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tB1.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("both phase 1 status=%s err=%s", done.Status, done.ErrorMessage)
	}
	bothPhase = 2
	tB2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: bothID})
	if err != nil {
		t.Fatalf("EnqueueXWork(both phase 2): %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tB2.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("both phase 2 status=%s err=%s", done.Status, done.ErrorMessage)
	}
	metaB, ok, err := libStore.GetItem("x:dynamic:" + bothID)
	if err != nil || !ok || len(metaB.NotePages) != 2 {
		t.Fatalf("metaB after pure-deletion re-cache: ok=%v err=%v pages=%+v", ok, err, metaB.NotePages)
	}
	if !metaB.NotePages[0].FromOrigin || metaB.NotePages[0].FromNestedOrigin ||
		!metaB.NotePages[1].FromOrigin || !metaB.NotePages[1].FromNestedOrigin {
		t.Fatalf("metaB.NotePages layer flags lost after pure-deletion: %+v", metaB.NotePages)
	}
	if metaB.Origin == nil || metaB.Origin.Origin == nil || metaB.Origin.Origin.Unavailable || metaB.Origin.Origin.Text != "内层带图正文" {
		t.Fatalf("metaB.Origin.Origin not monotonically preserved: %+v", metaB.Origin)
	}
	mediaByPathB := make(map[string]library.MediaFile, len(metaB.Media))
	for _, mf := range metaB.Media {
		mediaByPathB[mf.Path] = mf
	}
	m1, ok1 := mediaByPathB[metaB.NotePages[0].Image]
	m2, ok2 := mediaByPathB[metaB.NotePages[1].Image]
	if !ok1 || !m1.FromOrigin || m1.FromNestedOrigin || !ok2 || !m2.FromOrigin || !m2.FromNestedOrigin {
		t.Fatalf("metaB.Media layer flags lost after pure-deletion: m1=%+v m2=%+v", m1, m2)
	}

	// C. RT -> Quote -> Single progressive MP4 video persists FromNestedOrigin on cover + video,
	// and preserves it across monotonic safe re-cache.
	planner.setWorkPlan(singleVidID, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:                  site.X,
			ItemKey:               "x:dynamic:" + singleVidID,
			Kind:                  "dynamic",
			TargetID:              singleVidID,
			AuthorUID:             rtAuthorUID,
			AuthorUniqueID:        "rt_user",
			AuthorName:            "转推用户",
			Title:                 "RT @mid_user: 转发引用单视频",
			Desc:                  "RT @mid_user: 转发引用单视频",
			PubTs:                 1763840200,
			IsForward:             true,
			OriginID:              "1000000000000000930",
			OriginAuthorUID:       "1000000000000000092",
			OriginAuthorUniqueID:  "mid_user",
			OriginAuthorName:      "中层引用者",
			OriginText:            "中层引用单视频",
			OriginOrigin:          &site.NestedOriginSummary{Site: site.X, ID: "1000000000000000931", AuthorUID: "1000000000000000093", AuthorUniqueID: "inner_user", AuthorName: "视频原作者", Text: "内层视频"},
			VideoFromOrigin:       true,
			VideoFromNestedOrigin: true,
			MediaID:               "7_nested_single",
			VideoURLs:             []string{srv.URL + "/x/single_nested.mp4"},
			CoverURLs:             []string{srv.URL + "/x/cover.png"},
			Transport:             localTransport,
		}, nil
	})
	for run := 1; run <= 2; run++ {
		tC, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: singleVidID})
		if err != nil {
			t.Fatalf("EnqueueXWork(singleVid run %d): %v", run, err)
		}
		if done := waitForTaskTerminal(t, mgr, tC.TaskID, 10*time.Second); done.Status != "completed" {
			t.Fatalf("singleVid run %d status=%s err=%s", run, done.Status, done.ErrorMessage)
		}
		metaC, ok, err := libStore.GetItem("x:dynamic:" + singleVidID)
		if err != nil || !ok || metaC.Origin == nil || !metaC.Origin.VideoFromOrigin || metaC.Origin.Origin == nil {
			t.Fatalf("singleVid run %d metaC origin mismatch: ok=%v err=%v origin=%+v", run, ok, err, metaC.Origin)
		}
		var sawCover, sawVid bool
		for _, mf := range metaC.Media {
			if mf.Role == "cover" {
				sawCover = true
				if !mf.FromOrigin || !mf.FromNestedOrigin {
					t.Fatalf("singleVid run %d cover missing nested flag: %+v", run, mf)
				}
			}
			if mf.Role == "video" {
				sawVid = true
				if !mf.FromOrigin || !mf.FromNestedOrigin {
					t.Fatalf("singleVid run %d video missing nested flag: %+v", run, mf)
				}
			}
		}
		if !sawCover || !sawVid {
			t.Fatalf("singleVid run %d missing cover/video in Media: %+v", run, metaC.Media)
		}
	}

	// D. promoteSingleVideoPlanToSinglePage and syncPreservedV1References preserve FromNestedOrigin.
	promoted := promoteSingleVideoPlanToSinglePage(WorkDownloadPlan{
		MediaID:               "7_prom",
		VideoFromOrigin:       true,
		VideoFromNestedOrigin: true,
		VideoURLs:             []string{"https://video.twimg.com/ext_tw_video/prom/pu/vid/avc1/1280x720/hi.mp4"},
	})
	if len(promoted.Pages) != 1 || !promoted.Pages[0].FromOrigin || !promoted.Pages[0].FromNestedOrigin {
		t.Fatalf("promoteSingleVideoPlanToSinglePage lost FromNestedOrigin: %+v", promoted.Pages)
	}
	v1 := library.ItemMetadata{
		NotePages: []library.NotePageRecord{
			{Index: 2, Kind: "image", MediaID: "3_v1", FromOrigin: true, FromNestedOrigin: true, Image: "images/02.jpg", Width: 640, Height: 480},
		},
	}
	v2 := library.ItemMetadata{}
	syncPreservedV1References(&v2, v1, library.MediaFile{Role: "image", Path: "images/02.jpg", FromOrigin: true, FromNestedOrigin: true, Width: 640, Height: 480}, nil)
	if len(v2.NotePages) != 1 || !v2.NotePages[0].FromOrigin || !v2.NotePages[0].FromNestedOrigin {
		t.Fatalf("syncPreservedV1References lost FromNestedOrigin: %+v", v2.NotePages)
	}
}

func TestXNestedOriginSingleVideoFallbackUpgradesLegacyFlag(t *testing.T) {
	t.Parallel()
	mp4HD := buildProgressiveMP4WithDims(t, 1280, 720)
	mp4SD := buildProgressiveMP4WithDims(t, 640, 360)
	pngBytes := []byte{
		0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A,
		0x00, 0x00, 0x00, 0x0D, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xDE, 0x00, 0x00, 0x00, 0x0C, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xD7, 0x63, 0xF8, 0xCF, 0xC0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xDD, 0x8D,
		0xB0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4E,
		0x44, 0xAE, 0x42, 0x60, 0x82,
	}

	var (
		transientFail   atomic.Bool
		transientHits   atomic.Int32
		serveDowngraded atomic.Bool
		guardHits       atomic.Int32
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/cover.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngBytes)
		case "/x/transient_vid.mp4":
			transientHits.Add(1)
			if transientFail.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			serveRangeBytes(w, r, mp4HD, "video/mp4", 0, nil)
		case "/x/guard_vid.mp4":
			guardHits.Add(1)
			if serveDowngraded.Load() {
				serveRangeBytes(w, r, mp4SD, "video/mp4", 0, nil)
				return
			}
			serveRangeBytes(w, r, mp4HD, "video/mp4", 0, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, handler, 2)
	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)
	localTransport := site.XMediaTransport("TRACE-X-Test-UA", true)

	const (
		rtAuthorUID = "1000000000000000095"
		idTransient = "1000000000000000951"
		idGuard     = "1000000000000000952"
	)

	makePlan := func(targetID, mediaID, videoPath string, width, height int, bitrate int64, quality string, nested bool) WorkDownloadPlan {
		return WorkDownloadPlan{
			Site:                  site.X,
			ItemKey:               "x:dynamic:" + targetID,
			Kind:                  "dynamic",
			TargetID:              targetID,
			AuthorUID:             rtAuthorUID,
			AuthorUniqueID:        "rt_user",
			AuthorName:            "转推用户",
			Title:                 "RT @mid_user: 转发引用单视频",
			Desc:                  "RT @mid_user: 转发引用单视频",
			PubTs:                 1763840300,
			DurationSec:           2,
			IsForward:             true,
			OriginID:              "1000000000000000960",
			OriginAuthorUID:       "1000000000000000096",
			OriginAuthorUniqueID:  "mid_user",
			OriginAuthorName:      "中层引用者",
			OriginText:            "中层引用单视频",
			OriginOrigin:          &site.NestedOriginSummary{Site: site.X, ID: "1000000000000000961", AuthorUID: "1000000000000000097", AuthorUniqueID: "inner_user", AuthorName: "视频原作者", Text: "内层视频"},
			VideoFromOrigin:       true,
			VideoFromNestedOrigin: nested,
			MediaID:               mediaID,
			Width:                 width,
			Height:                height,
			Bitrate:               bitrate,
			Codec:                 "avc",
			QualityName:           quality,
			VideoGear:             quality,
			VideoURLs:             []string{srv.URL + videoPath},
			CoverURLs:             []string{srv.URL + "/x/cover.png"},
			Transport:             localTransport,
		}
	}

	assertCoverAndVideoFlags := func(label, targetID string, wantNested bool) library.ItemMetadata {
		t.Helper()
		meta, ok, err := libStore.GetItem("x:dynamic:" + targetID)
		if err != nil || !ok {
			t.Fatalf("%s: GetItem(%s): ok=%v err=%v", label, targetID, ok, err)
		}
		var sawCover, sawVideo bool
		for _, mf := range meta.Media {
			switch mf.Role {
			case "cover":
				sawCover = true
				if !mf.FromOrigin || mf.FromNestedOrigin != wantNested {
					t.Fatalf("%s: cover flags = (origin=%v, nested=%v), want (true, %v): %+v", label, mf.FromOrigin, mf.FromNestedOrigin, wantNested, mf)
				}
			case "video":
				sawVideo = true
				if !mf.FromOrigin || mf.FromNestedOrigin != wantNested {
					t.Fatalf("%s: video flags = (origin=%v, nested=%v), want (true, %v): %+v", label, mf.FromOrigin, mf.FromNestedOrigin, wantNested, mf)
				}
			}
		}
		if !sawCover || !sawVideo {
			t.Fatalf("%s: missing cover/video in Media: %+v", label, meta.Media)
		}
		return meta
	}

	// 1. Transient non-site-stop download error fallback (copyLocalMediaToStageAllowModified):
	//    Legacy single-video item (FromOrigin=true, FromNestedOrigin=false) re-cached with
	//    upgraded plan (FromNestedOrigin=true) whose remote download fails must still upgrade
	//    both cover and video.mp4 to FromNestedOrigin=true while retaining local 720p MP4.
	var transientPhase atomic.Int32
	transientPhase.Store(1)
	planner.setWorkPlan(idTransient, func(_ int) (WorkDownloadPlan, error) {
		if transientPhase.Load() == 1 {
			return makePlan(idTransient, "7_leg_tr", "/x/transient_vid.mp4", 1280, 720, 2176000, "720P", false), nil
		}
		return makePlan(idTransient, "7_leg_tr", "/x/transient_vid.mp4", 1920, 1080, 10368000, "1080P", true), nil
	})
	tTr1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idTransient})
	if err != nil {
		t.Fatalf("EnqueueXWork(transient initial): %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tTr1.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("transient initial status=%s err=%s", done.Status, done.ErrorMessage)
	}
	assertCoverAndVideoFlags("transient initial", idTransient, false)

	transientPhase.Store(2)
	transientFail.Store(true)
	transientHits.Store(0)
	tTr2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idTransient})
	if err != nil {
		t.Fatalf("EnqueueXWork(transient fallback): %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tTr2.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("transient fallback status=%s err=%s", done.Status, done.ErrorMessage)
	}
	if transientHits.Load() < 1 {
		t.Fatal("transient fallback: expected upgrade download attempt to hit CDN")
	}
	metaTr := assertCoverAndVideoFlags("transient fallback", idTransient, true)
	if metaTr.DouyinVideo == nil || metaTr.DouyinVideo.Width != 1280 || metaTr.DouyinVideo.Height != 720 || metaTr.DouyinVideo.Bitrate != 2176000 {
		t.Fatalf("transient fallback must preserve local 720p DouyinVideo, got %+v", metaTr.DouyinVideo)
	}
	if diskBytes, err := os.ReadFile(filepath.Join(metaTr.ItemDir, "video.mp4")); err != nil || !bytes.Equal(diskBytes, mp4HD) {
		t.Fatalf("transient fallback must retain original 720p video.mp4 bytes (err=%v len=%d want=%d)", err, len(diskBytes), len(mp4HD))
	}

	// 2. Post-download pixel non-downgrade guard fallback (copyLocalMediaToStageAs):
	//    Legacy single-video item re-cached with upgraded plan (1080P, FromNestedOrigin=true)
	//    where CDN serves downgraded 640x360 MP4 must discard 360p, retain local 720p MP4,
	//    and upgrade both cover and video.mp4 to FromNestedOrigin=true (no split-brain).
	var guardPhase atomic.Int32
	guardPhase.Store(1)
	planner.setWorkPlan(idGuard, func(_ int) (WorkDownloadPlan, error) {
		if guardPhase.Load() == 1 {
			return makePlan(idGuard, "7_leg_gd", "/x/guard_vid.mp4", 1280, 720, 2176000, "720P", false), nil
		}
		return makePlan(idGuard, "7_leg_gd", "/x/guard_vid.mp4", 1920, 1080, 10368000, "1080P", true), nil
	})
	tGd1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idGuard})
	if err != nil {
		t.Fatalf("EnqueueXWork(guard initial): %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tGd1.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("guard initial status=%s err=%s", done.Status, done.ErrorMessage)
	}
	assertCoverAndVideoFlags("guard initial", idGuard, false)

	guardPhase.Store(2)
	serveDowngraded.Store(true)
	guardHits.Store(0)
	tGd2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idGuard})
	if err != nil {
		t.Fatalf("EnqueueXWork(guard fallback): %v", err)
	}
	if done := waitForTaskTerminal(t, mgr, tGd2.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("guard fallback status=%s err=%s", done.Status, done.ErrorMessage)
	}
	if guardHits.Load() < 1 {
		t.Fatal("guard fallback: expected upgrade attempt to hit CDN before pixel non-downgrade rejection")
	}
	metaGd := assertCoverAndVideoFlags("guard fallback", idGuard, true)
	if metaGd.DouyinVideo == nil || metaGd.DouyinVideo.Width != 1280 || metaGd.DouyinVideo.Height != 720 || metaGd.DouyinVideo.Bitrate != 2176000 {
		t.Fatalf("guard fallback must preserve local 720p DouyinVideo, got %+v", metaGd.DouyinVideo)
	}
	if diskBytes, err := os.ReadFile(filepath.Join(metaGd.ItemDir, "video.mp4")); err != nil || !bytes.Equal(diskBytes, mp4HD) {
		t.Fatalf("guard fallback must retain original 720p video.mp4 bytes (err=%v len=%d want=%d)", err, len(diskBytes), len(mp4HD))
	}
}

func TestXSingleVideoPreRollElstDurationNoFalseConflict(t *testing.T) {
	t.Parallel()
	mp4Payload := buildXPreRollElstMP4(t, 78.0, 3.0, 78.0)
	jpegPayload := syntheticJPEGMini()

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if host == "" {
			host = strings.ToLower(r.URL.Host)
		}
		switch {
		case host == "video.twimg.com" && r.URL.Path == "/ext_tw_video/9901/pu/vid/elst_78s.mp4":
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)
		case host == "pbs.twimg.com" && r.URL.Path == "/ext_tw_video_thumb/9901/pu/img/cover.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(jpegPayload)))
			_, _ = w.Write(jpegPayload)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})

	const (
		tweetID = "100000000000009901"
		mediaID = "7_100000000000009901"
	)
	workPlan := WorkDownloadPlan{
		Site:         site.X,
		ItemKey:      "x:dynamic:" + tweetID,
		TargetID:     tweetID,
		Kind:         "dynamic",
		CanonicalURL: "https://x.com/synth_elst/status/" + tweetID,
		AuthorUID:    "9900001",
		AuthorName:   "合成创作者",
		Title:        "合成 pre-roll elst 视频",
		Desc:         "合成 pre-roll elst 视频",
		PubTs:        1763800901,
		MediaID:      mediaID,
		DurationSec:  78,
		Width:        1280,
		Height:       720,
		Codec:        "avc",
		QualityName:  "720P",
		VideoURLs:    []string{"https://video.twimg.com/ext_tw_video/9901/pu/vid/elst_78s.mp4"},
		CoverURLs:    []string{"https://pbs.twimg.com/ext_tw_video_thumb/9901/pu/img/cover.jpg"},
		Transport:    site.XMediaTransport("TRACE-X-Test-UA", false),
	}

	planner := newFakeXSitePlanner()
	planner.setWorkPlan(tweetID, func(_ int) (WorkDownloadPlan, error) {
		return workPlan, nil
	})
	mgr.RegisterWorkPlanner(planner)

	task, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: tweetID})
	if err != nil {
		t.Fatalf("EnqueueXWork: %v", err)
	}
	done := waitForTaskTerminal(t, mgr, task.TaskID, 10*time.Second)
	if done.Status != "completed" {
		t.Fatalf("download failed: status=%s err=%s", done.Status, done.ErrorMessage)
	}

	saved, ok, err := libStore.GetItem("x:dynamic:" + tweetID)
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if saved.Duration != 78 {
		t.Fatalf("saved item.Duration = %d, want 78 (not inflated 81)", saved.Duration)
	}
	var videoDur int
	for _, mf := range saved.Media {
		if mf.Role == "video" {
			videoDur = mf.Duration
		}
	}
	if videoDur != 78 {
		t.Fatalf("saved media[video].Duration = %d, want 78", videoDur)
	}

	evalPlan := workPlan
	if saved.DouyinVideo != nil && saved.DouyinVideo.Width > 0 && saved.DouyinVideo.Height > 0 {
		evalPlan.Width = saved.DouyinVideo.Width
		evalPlan.Height = saved.DouyinVideo.Height
		evalPlan.Bitrate = saved.DouyinVideo.Bitrate
	}
	report := EvaluateWorkPlan(saved, evalPlan, WorkEvalOptions{
		Origin:             "full_cache",
		TrustManifestMedia: true,
	})
	if report.Verdict != WorkVerdictNoOp {
		t.Fatalf("EvaluateWorkPlan after elst download = %q (safeReasons=%v conflict=%+v), want %q", report.Verdict, report.SafeWorkReasons, report.Conflict, WorkVerdictNoOp)
	}

	// Same MediaID with a genuine remote duration change must still raise ConflictReasonMedia.
	changedPlan := evalPlan
	changedPlan.DurationSec = 40
	changedReport := EvaluateWorkPlan(saved, changedPlan, WorkEvalOptions{
		Origin:             "full_cache",
		TrustManifestMedia: true,
	})
	if changedReport.Verdict != WorkVerdictConflict || changedReport.Conflict == nil || changedReport.Conflict.ReasonKind != ConflictReasonMedia {
		t.Fatalf("expected ConflictReasonMedia for genuine 78s->40s duration change, got verdict=%q conflict=%+v", changedReport.Verdict, changedReport.Conflict)
	}
}
