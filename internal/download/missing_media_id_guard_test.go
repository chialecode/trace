package download

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func buildDistinctSynthJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((int(c.R) + x*3) & 0xff),
				G: uint8((int(c.G) + y*5) & 0xff),
				B: c.B,
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func buildSynthSingleMP4ForTest(t *testing.T, frames int) []byte {
	t.Helper()
	vBytes, err := BuildSyntheticVideoM4S(frames, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	tmp := t.TempDir()
	vp := filepath.Join(tmp, "v.m4s")
	ap := filepath.Join(tmp, "a.m4s")
	out := filepath.Join(tmp, "out.mp4")
	if err := os.WriteFile(vp, vBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ap, aBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MuxDASHFiles(vp, ap, out); err != nil {
		t.Fatalf("MuxDASHFiles: %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestClassifyWorkPlanMissingMediaIDGuards(t *testing.T) {
	dir := t.TempDir()
	imgSmall := buildDistinctSynthJPEG(t, 80, 60, color.RGBA{R: 180, G: 40, B: 40, A: 255})
	mp4Bytes := buildSynthSingleMP4ForTest(t, 60)

	writeLocal := func(sub, rel string, data []byte) string {
		t.Helper()
		itemDir := filepath.Join(dir, sub)
		full := filepath.Join(itemDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return itemDir
	}

	// 1. Old ID-less manifests across Douyin, Weibo, and X: remote has same count
	//    but different dimensions / upgrade candidate -> MUST conflict, never silently replace.
	for _, s := range []site.ID{site.Douyin, site.Weibo, site.X} {
		itemDir := writeLocal("idless-"+string(s), "images/01.jpg", imgSmall)
		local := library.ItemMetadata{
			Version: 1, Site: string(s), Kind: "dynamic",
			ID: string(s) + ":dynamic:29501", RawID: "29501", ItemKey: string(s) + ":dynamic:29501",
			Status: "complete", Desc: "正文未变", Text: "正文未变", ItemDir: itemDir,
			NeedsMediaIDBackfill: true,
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60},
			},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgSmall)), SHA256: sha256HexBytes(imgSmall), Width: 80, Height: 60},
			},
		}
		plan := WorkDownloadPlan{
			Site: s, Kind: "dynamic", TargetID: "29501", Desc: "正文未变",
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "remote_new_id", ImageURLs: []string{"https://example.invalid/new.jpg"}, Width: 120, Height: 90},
			},
		}
		notice, conflict, err := classifyWorkPlanVsLocal(local, plan, local.ItemKey, local.RawID, nil)
		if err != nil || !conflict || notice.ReasonKind != ConflictReasonMedia || !IsMissingMediaIDGuardSummary(notice.RemoteSummary) {
			t.Fatalf("%s ID-less image dim change/upgrade must conflict: conflict=%v notice=%+v err=%v", s, conflict, notice, err)
		}
	}

	// 2. Old ID-less Weibo post: author edited only the image (EditCount > 0, text & dims identical) -> MUST conflict.
	wbEditDir := writeLocal("wb-edit", "images/01.jpg", imgSmall)
	wbEditLocal := library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic",
		ID: "weibo:dynamic:29502", RawID: "29502", ItemKey: "weibo:dynamic:29502",
		Status: "complete", Text: "仅换配图正文未变", ItemDir: wbEditDir,
		EditCount: 0, NeedsMediaIDBackfill: true,
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60},
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgSmall)), SHA256: sha256HexBytes(imgSmall), Width: 80, Height: 60},
		},
	}
	wbEditPlan := WorkDownloadPlan{
		Site: site.Weibo, Kind: "dynamic", TargetID: "29502", Desc: "仅换配图正文未变", EditCount: 1,
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "006swappedpic", ImageURLs: []string{"https://wx1.sinaimg.cn/large/006swappedpic.jpg"}, Width: 80, Height: 60},
		},
	}
	if notice, conflict, err := classifyWorkPlanVsLocal(wbEditLocal, wbEditPlan, wbEditLocal.ItemKey, wbEditLocal.RawID, nil); err != nil || !conflict || notice.ReasonKind != ConflictReasonMedia {
		t.Fatalf("Weibo ID-less EditCount bump must conflict: conflict=%v notice=%+v err=%v", conflict, notice, err)
	}

	// 3. Old ID-less single video (Douyin): same duration, higher resolution upgrade -> MUST conflict, never silently replace.
	dyVidDir := writeLocal("dy-vid", "video.mp4", mp4Bytes)
	dyVidLocal := library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video",
		ID: "douyin:video:29503", RawID: "29503", ItemKey: "douyin:video:29503",
		Status: "complete", Desc: "单视频", Duration: 2, ItemDir: dyVidDir,
		NeedsMediaIDBackfill: true,
		DouyinVideo:          &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280, Bitrate: 500000},
		Media: []library.MediaFile{
			{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: sha256HexBytes(mp4Bytes), Width: 720, Height: 1280},
		},
	}
	dyVidPlan := WorkDownloadPlan{
		Site: site.Douyin, Kind: "video", TargetID: "29503", Desc: "单视频", DurationSec: 2,
		MediaID: "v0200fg10000swapped", Width: 1080, Height: 1920, Bitrate: 2000000,
		VideoURLs: []string{"https://example.invalid/video.mp4"},
	}
	if notice, conflict, err := classifyWorkPlanVsLocal(dyVidLocal, dyVidPlan, dyVidLocal.ItemKey, dyVidLocal.RawID, nil); err != nil || !conflict || notice.ReasonKind != ConflictReasonMedia || !IsMissingMediaIDGuardSummary(notice.RemoteSummary) {
		t.Fatalf("Douyin ID-less single video upgrade must conflict: conflict=%v notice=%+v err=%v", conflict, notice, err)
	}

	// 4. Identity-less single video must NOT bypass conflict via bare duration matching during superset enrichment.
	dyVidMultiPlan := WorkDownloadPlan{
		Site: site.Douyin, Kind: "dynamic", TargetID: "29503", Desc: "单视频",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "video", MediaID: "v0200fg10000swapped", DurationSec: 2, VideoURLs: []string{"https://example.invalid/v1.mp4"}, Width: 720, Height: 1280},
			{Index: 2, Kind: "image", MediaID: "tos-cn-i-0813_img2", ImageURLs: []string{"https://example.invalid/i2.jpg"}, Width: 80, Height: 60},
		},
	}
	if notice, conflict, err := classifyWorkPlanVsLocal(dyVidLocal, dyVidMultiPlan, dyVidLocal.ItemKey, dyVidLocal.RawID, nil); err != nil || !conflict || notice.ReasonKind != ConflictReasonMedia {
		t.Fatalf("ID-less video must not match superset page by bare duration: conflict=%v notice=%+v err=%v", conflict, notice, err)
	}

	// 4b. Old ID-less Weibo GIF slot stored as MP4 fallback + remote now offering .gif candidate -> MUST conflict.
	wbGifDir := writeLocal("wb-gif-mp4", "images/01.mp4", mp4Bytes)
	wbGifLocal := library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic",
		ID: "weibo:dynamic:29504", RawID: "29504", ItemKey: "weibo:dynamic:29504",
		Status: "complete", Text: "动图", ItemDir: wbGifDir,
		NeedsMediaIDBackfill: true,
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", GIF: true, Video: "images/01.mp4", Width: 80, Height: 60},
		},
		Media: []library.MediaFile{
			{Role: "video", Path: "images/01.mp4", GIF: true, Bytes: int64(len(mp4Bytes)), SHA256: sha256HexBytes(mp4Bytes), Width: 80, Height: 60},
		},
	}
	wbGifPlan := WorkDownloadPlan{
		Site: site.Weibo, Kind: "dynamic", TargetID: "29504", Desc: "动图",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "gif", MediaID: "006gifnew123", ImageURLs: []string{"https://wx1.sinaimg.cn/large/006gifnew123.gif"}, Width: 80, Height: 60},
		},
	}
	if notice, conflict, err := classifyWorkPlanVsLocal(wbGifLocal, wbGifPlan, wbGifLocal.ItemKey, wbGifLocal.RawID, nil); err != nil || !conflict || notice.ReasonKind != ConflictReasonMedia {
		t.Fatalf("ID-less Weibo MP4-GIF slot replaced by remote .gif must conflict: conflict=%v notice=%+v err=%v", conflict, notice, err)
	}

	// 4c. Locally-modified valid ID-less image (hash differs from manifest, decodable JPEG) still protected by guard.
	modImg := buildDistinctSynthJPEG(t, 80, 60, color.RGBA{R: 10, G: 200, B: 200, A: 255})
	modDir := writeLocal("idless-locally-mod", "images/01.jpg", modImg)
	modLocal := library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic",
		ID: "weibo:dynamic:29505", RawID: "29505", ItemKey: "weibo:dynamic:29505",
		Status: "complete", Text: "本地编辑后", ItemDir: modDir,
		NeedsMediaIDBackfill: true,
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60}},
		Media: []library.MediaFile{
			// Deliberately store stale SHA256 (hash of imgSmall, not modImg) to simulate post-self-heal local edit.
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgSmall)), SHA256: sha256HexBytes(imgSmall), Width: 80, Height: 60},
		},
	}
	modPlan := WorkDownloadPlan{
		Site: site.Weibo, Kind: "dynamic", TargetID: "29505", Desc: "本地编辑后",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "006modremote", ImageURLs: []string{"https://wx1.sinaimg.cn/large/006modremote.jpg"}, Width: 160, Height: 120},
		},
	}
	if notice, conflict, err := classifyWorkPlanVsLocal(modLocal, modPlan, modLocal.ItemKey, modLocal.RawID, nil); err != nil || !conflict || notice.ReasonKind != ConflictReasonMedia {
		t.Fatalf("locally-modified valid ID-less image must remain guarded: conflict=%v notice=%+v err=%v", conflict, notice, err)
	}

	// 5. Offline derivation from raw item.json Media[].Source enables exact same-dims swap detection
	//    across Douyin, Weibo, and X (and zero false conflicts on X xmedia:<tok> vs GraphQL 3_<id>).
	deriveCases := []struct {
		name      string
		site      site.ID
		rawSource string
		sameID    string
		sameURL   string
		swapID    string
		swapURL   string
	}{
		{
			name:      "douyin",
			site:      site.Douyin,
			rawSource: "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/origImg123456~tplv-dy-aweme-images:q75.jpeg?x-expires=123",
			sameID:    "tos-cn-i-0813_origImg123456",
			sameURL:   "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/origImg123456~noop.image",
			swapID:    "tos-cn-i-0813_swapImg999999",
			swapURL:   "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/swapImg999999~noop.image",
		},
		{
			name:      "weibo",
			site:      site.Weibo,
			rawSource: "https://wx1.sinaimg.cn/large/006orig12ly1abcdef12345.jpg",
			sameID:    "006orig12ly1abcdef12345",
			sameURL:   "https://wx2.sinaimg.cn/large/006orig12ly1abcdef12345.jpg",
			swapID:    "006swap99ly1zzzzzz99999",
			swapURL:   "https://wx2.sinaimg.cn/large/006swap99ly1zzzzzz99999.jpg",
		},
		{
			name:      "x",
			site:      site.X,
			rawSource: "https://pbs.twimg.com/media/OrigXToken123?format=jpg&name=orig",
			sameID:    "3_1900111222333",
			sameURL:   "https://pbs.twimg.com/media/OrigXToken123?format=jpg&name=orig",
			swapID:    "3_1900999888777",
			swapURL:   "https://pbs.twimg.com/media/SwapXToken999?format=jpg&name=orig",
		},
	}
	for _, tc := range deriveCases {
		t.Run("offline_derive_"+tc.name, func(t *testing.T) {
			itemDir := writeLocal("derive-"+tc.name, "images/01.jpg", imgSmall)
			rawMeta := map[string]any{
				"version": 1, "site": string(tc.site), "kind": "dynamic",
				"id": string(tc.site) + ":dynamic:29510", "rawId": "29510",
				"status": "complete", "desc": "正文", "text": "正文",
				"notePages": []map[string]any{
					{"index": 1, "kind": "image", "image": "images/01.jpg", "width": 80, "height": 60},
				},
				"media": []map[string]any{
					{"role": "image", "path": "images/01.jpg", "source": tc.rawSource, "bytes": len(imgSmall), "sha256": sha256HexBytes(imgSmall), "width": 80, "height": 60},
				},
			}
			rawJSON, err := json.Marshal(rawMeta)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(itemDir, "item.json"), rawJSON, 0o600); err != nil {
				t.Fatal(err)
			}
			local, err := library.ParseItemMetadata(rawJSON)
			if err != nil {
				t.Fatal(err)
			}
			local.ItemDir = itemDir
			local.ItemKey = string(tc.site) + ":dynamic:29510"

			// Same image -> NO false conflict.
			samePlan := WorkDownloadPlan{
				Site: tc.site, Kind: "dynamic", TargetID: "29510", Desc: "正文",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: tc.sameID, ImageURLs: []string{tc.sameURL}, Width: 80, Height: 60},
				},
			}
			if notice, conflict, err := classifyWorkPlanVsLocal(local, samePlan, local.ItemKey, local.RawID, nil); err != nil || conflict {
				t.Fatalf("%s unchanged after offline derivation caused false conflict: conflict=%v notice=%+v err=%v", tc.name, conflict, notice, err)
			}

			// Swapped image with IDENTICAL count & dimensions -> MUST conflict!
			swapPlan := WorkDownloadPlan{
				Site: tc.site, Kind: "dynamic", TargetID: "29510", Desc: "正文",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: tc.swapID, ImageURLs: []string{tc.swapURL}, Width: 80, Height: 60},
				},
			}
			if notice, conflict, err := classifyWorkPlanVsLocal(local, swapPlan, local.ItemKey, local.RawID, nil); err != nil || !conflict || notice.ReasonKind != ConflictReasonMedia {
				t.Fatalf("%s swapped same-dims image after offline derivation MUST conflict: conflict=%v notice=%+v err=%v", tc.name, conflict, notice, err)
			}
		})
	}
}

func TestWeiboLegacySingleVideoVerifiedByOwnVideoLink(t *testing.T) {
	mp4Bytes := buildSynthSingleMP4ForTest(t, 60)
	itemDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(itemDir, "video.mp4"), mp4Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	local := library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic",
		ID: "weibo:dynamic:29510", RawID: "29510", ItemKey: "weibo:dynamic:29510",
		Status: "complete", Text: "旧清单视频", Duration: 2, ItemDir: itemDir,
		NeedsMediaIDBackfill: true,
		DouyinVideo:          &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280, Bitrate: 500000},
		Media: []library.MediaFile{
			{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: sha256HexBytes(mp4Bytes), Width: 720, Height: 1280},
		},
		Links: []library.ItemLink{{Label: "作者的微博视频", URL: "https://weibo.com/tv/show/1034:5323617005666392"}},
	}
	plan := func(mediaID string) WorkDownloadPlan {
		return WorkDownloadPlan{
			Site: site.Weibo, Kind: "dynamic", TargetID: "29510", Desc: "旧清单视频", DurationSec: 2,
			MediaID: mediaID, AssetIDs: []string{mediaID}, Width: 1080, Height: 1920, Bitrate: 2000000,
			VideoURLs: []string{"https://f.video.weibocdn.com/o0/new.mp4"},
		}
	}

	if notice, conflict, err := classifyWorkPlanVsLocal(local, plan("1034:5323617005666392"), local.ItemKey, local.RawID, nil); err != nil || conflict {
		t.Fatalf("same ObjectID as the cached video link must allow the upgrade: conflict=%v notice=%+v err=%v", conflict, notice, err)
	}
	notice, conflict, err := classifyWorkPlanVsLocal(local, plan("1034:9999999999999999"), local.ItemKey, local.RawID, nil)
	// Once the ID is known the conflict is a real replacement, not a guard
	// conflict that startup self-heal could later dismiss.
	if err != nil || !conflict || notice.ReasonKind != ConflictReasonMedia || notice.RemoteSummary == "" || IsMissingMediaIDGuardSummary(notice.RemoteSummary) {
		t.Fatalf("a different ObjectID must conflict as a replaced video: conflict=%v notice=%+v err=%v", conflict, notice, err)
	}
}

func TestMissingMediaIDAutoPathAdditiveOnlyAndNoSilentReplace(t *testing.T) {
	imgOrig1 := buildDistinctSynthJPEG(t, 80, 60, color.RGBA{R: 20, G: 180, B: 40, A: 255})
	imgSwapSameDims := buildDistinctSynthJPEG(t, 80, 60, color.RGBA{R: 220, G: 30, B: 30, A: 255})
	imgSwapLarger := buildDistinctSynthJPEG(t, 140, 100, color.RGBA{R: 220, G: 30, B: 200, A: 255})
	imgAdded2 := buildDistinctSynthJPEG(t, 96, 72, color.RGBA{R: 30, G: 90, B: 220, A: 255})
	mp4Orig := buildSynthSingleMP4ForTest(t, 60)
	mp4Swap := buildSynthSingleMP4ForTest(t, 64)

	serveBytes := func(w http.ResponseWriter, ct string, data []byte) {
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/swap_same.jpg":
			serveBytes(w, "image/jpeg", imgSwapSameDims)
		case "/swap_large.jpg":
			serveBytes(w, "image/jpeg", imgSwapLarger)
		case "/added2.jpg":
			serveBytes(w, "image/jpeg", imgAdded2)
		case "/media/OrigXTok12345":
			serveBytes(w, "image/jpeg", imgOrig1)
		case "/media/SwapXTok99999":
			serveBytes(w, "image/jpeg", imgSwapSameDims)
		case "/video_swap.mp4":
			serveBytes(w, "video/mp4", mp4Swap)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	cacheDir := lib.LibraryRoots()[0]
	var mu sync.Mutex
	var conflicts []ConflictNotice
	mgr.SetConflictHandler(func(n ConflictNotice) {
		mu.Lock()
		conflicts = append(conflicts, n)
		mu.Unlock()
	})
	wbTr := site.WeiboMediaTransport("TRACE-Test-UA", true)
	dyTr := site.DouyinVODTransport("TRACE-Test-UA", true)
	xTr := site.XMediaTransport("TRACE-Test-UA", true)

	// Case 1: Old ID-less Weibo post, remote has same count (1) but swapped larger image.
	// Auto/queue recheck MUST report conflict and NEVER replace local images/01.jpg.
	wb1Dir := filepath.Join(cacheDir, "weibo", "1000000001", "posts", "595001")
	if err := os.MkdirAll(filepath.Join(wb1Dir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wb1Dir, "images", "01.jpg"), imgOrig1, 0o600); err != nil {
		t.Fatal(err)
	}
	wb1Meta := library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "weibo:dynamic:595001", RawID: "595001",
		Status: "complete", Title: "旧微博", Text: "旧微博正文",
		Author:               library.ItemAuthor{Site: "weibo", UID: "1000000001", Name: "作者1"},
		NeedsMediaIDBackfill: true,
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60}},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgOrig1)), SHA256: sha256HexBytes(imgOrig1), Width: 80, Height: 60},
		},
	}
	if _, err := lib.SaveItem(wb1Dir, wb1Meta); err != nil {
		t.Fatal(err)
	}
	wb1SwapPlan := WorkDownloadPlan{
		Site: site.Weibo, Kind: "dynamic", TargetID: "595001",
		AuthorUID: "1000000001", AuthorName: "作者1", Title: "旧微博", Desc: "旧微博正文",
		Transport: wbTr,
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "006swappednew", ImageURLs: []string{srv.URL + "/swap_large.jpg"}, Width: 140, Height: 100},
		},
	}
	t1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: "595001", Source: "queue", Plan: &wb1SwapPlan})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork case1: %v", err)
	}
	done1 := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second)
	if done1.Status != "failed" || done1.ErrorKind != "conflict" {
		t.Fatalf("case1 expected conflict failure, got status=%s kind=%s msg=%s", done1.Status, done1.ErrorKind, done1.ErrorMessage)
	}
	got1, err := os.ReadFile(filepath.Join(wb1Dir, "images", "01.jpg"))
	if err != nil || !bytes.Equal(got1, imgOrig1) {
		t.Fatalf("case1 local images/01.jpg was modified! err=%v len=%d", err, len(got1))
	}

	// Case 2: Old ID-less Weibo post with NeedsCompletion (slot 1 valid ID-less, slot 2 missing).
	// Remote serves different bytes for slot 1 (same dims) + valid slot 2.
	// Auto completion MUST download missing slot 2, NEVER overwrite valid slot 1, and backfill IDs!
	wb2Dir := filepath.Join(cacheDir, "weibo", "1000000001", "posts", "595002")
	if err := os.MkdirAll(filepath.Join(wb2Dir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wb2Dir, "images", "01.jpg"), imgOrig1, 0o600); err != nil {
		t.Fatal(err)
	}
	wb2Meta := library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "weibo:dynamic:595002", RawID: "595002",
		Status: "partial", Title: "缺图补全", Text: "缺图补全正文",
		Author:               library.ItemAuthor{Site: "weibo", UID: "1000000001", Name: "作者1"},
		NeedsMediaIDBackfill: true,
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60},
			{Index: 2, Kind: "image", Image: "", Width: 96, Height: 72},
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgOrig1)), SHA256: sha256HexBytes(imgOrig1), Width: 80, Height: 60},
		},
		Missing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "临时网络失败"}},
	}
	if _, err := lib.SaveItem(wb2Dir, wb2Meta); err != nil {
		t.Fatal(err)
	}
	wb2CompPlan := WorkDownloadPlan{
		Site: site.Weibo, Kind: "dynamic", TargetID: "595002",
		AuthorUID: "1000000001", AuthorName: "作者1", Title: "缺图补全", Desc: "缺图补全正文",
		Transport: wbTr,
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "006slot1id", ImageURLs: []string{srv.URL + "/swap_same.jpg"}, Width: 80, Height: 60},
			{Index: 2, Kind: "image", MediaID: "006slot2id", ImageURLs: []string{srv.URL + "/added2.jpg"}, Width: 96, Height: 72},
		},
	}
	t2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: "595002", Source: "auto", Plan: &wb2CompPlan})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork case2: %v", err)
	}
	done2 := waitForTaskTerminal(t, mgr, t2.TaskID, 10*time.Second)
	if done2.Status != "completed" {
		t.Fatalf("case2 expected additive completion to succeed, got status=%s kind=%s msg=%s attempts=%+v files=%+v", done2.Status, done2.ErrorKind, done2.ErrorMessage, done2.Attempts, done2.Files)
	}
	got2Slot1, err := os.ReadFile(filepath.Join(wb2Dir, "images", "01.jpg"))
	if err != nil || !bytes.Equal(got2Slot1, imgOrig1) {
		t.Fatalf("case2 existing valid ID-less slot 1 MUST NOT be replaced! err=%v", err)
	}
	got2Slot2, err := os.ReadFile(filepath.Join(wb2Dir, "images", "02.jpg"))
	if err != nil || !bytes.Equal(got2Slot2, imgAdded2) {
		t.Fatalf("case2 missing slot 2 was not completed! err=%v", err)
	}
	saved2, ok, err := lib.GetItem("weibo:dynamic:595002")
	if err != nil || !ok {
		t.Fatalf("GetItem case2: ok=%v err=%v", ok, err)
	}
	if saved2.NeedsMediaIDBackfill {
		t.Fatal("case2 expected NeedsMediaIDBackfill cleared after ID backfill")
	}
	if len(saved2.AssetIDs) != 2 || saved2.AssetIDs[0] != "006slot1id" || saved2.AssetIDs[1] != "006slot2id" {
		t.Fatalf("case2 unexpected AssetIDs after backfill: %v", saved2.AssetIDs)
	}

	// Case 3: Old ID-less Douyin single video, remote same duration + higher res upgrade -> conflict, video.mp4 untouched!
	dyDir := filepath.Join(cacheDir, "douyin", "MS4wLjABAAAA_sec1", "works", "795003")
	if err := os.MkdirAll(dyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dyDir, "video.mp4"), mp4Orig, 0o600); err != nil {
		t.Fatal(err)
	}
	dyMeta := library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "douyin:video:795003", RawID: "795003",
		Status: "complete", Title: "旧视频", Desc: "旧视频", Duration: 2,
		Author:               library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_sec1", Name: "抖音作者"},
		NeedsMediaIDBackfill: true,
		DouyinVideo:          &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280, Bitrate: 500000},
		Media: []library.MediaFile{
			{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Orig)), SHA256: sha256HexBytes(mp4Orig), Width: 720, Height: 1280},
		},
	}
	if _, err := lib.SaveItem(dyDir, dyMeta); err != nil {
		t.Fatal(err)
	}
	dySwapPlan := WorkDownloadPlan{
		Site: site.Douyin, Kind: "video", TargetID: "795003",
		AuthorUID: "MS4wLjABAAAA_sec1", AuthorName: "抖音作者", Title: "旧视频", Desc: "旧视频", DurationSec: 2,
		MediaID: "v0200fg10000newvid", Width: 1080, Height: 1920, Bitrate: 2500000,
		VideoURLs: []string{srv.URL + "/video_swap.mp4"},
		Transport: dyTr,
	}
	t3, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: "795003", Source: "auto", Plan: &dySwapPlan})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork case3: %v", err)
	}
	done3 := waitForTaskTerminal(t, mgr, t3.TaskID, 10*time.Second)
	if done3.Status != "failed" || done3.ErrorKind != "conflict" {
		t.Fatalf("case3 expected conflict failure, got status=%s kind=%s msg=%s", done3.Status, done3.ErrorKind, done3.ErrorMessage)
	}
	got3, err := os.ReadFile(filepath.Join(dyDir, "video.mp4"))
	if err != nil || !bytes.Equal(got3, mp4Orig) {
		t.Fatalf("case3 local video.mp4 was modified! err=%v", err)
	}

	// Case 4: X legacy item with Media[].Source in raw item.json (no MediaID/AssetIDs).
	// 4a: Swapped same-dims image -> offline derivation catches conflict, local images/01.jpg untouched!
	// 4b: Matching image URL + GraphQL MediaKey + added 2nd image -> NO false conflict, caches slot 2, upgrades MediaID to 3_1995004!
	xDir := filepath.Join(cacheDir, "x", "1000000002", "posts", "1995004")
	if err := os.MkdirAll(filepath.Join(xDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xDir, "images", "01.jpg"), imgOrig1, 0o600); err != nil {
		t.Fatal(err)
	}
	xMeta := library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "x:dynamic:1995004", RawID: "1995004",
		Status: "complete", Title: "旧X帖", Text: "旧X帖正文",
		Author:    library.ItemAuthor{Site: "x", UID: "1000000002", Name: "X作者"},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 80, Height: 60}},
		Media: []library.MediaFile{
			{
				Role: "image", Path: "images/01.jpg",
				Source: "https://pbs.twimg.com/media/OrigXTok12345?format=jpg&name=orig",
				Bytes:  int64(len(imgOrig1)), SHA256: sha256HexBytes(imgOrig1), Width: 80, Height: 60,
			},
		},
	}
	if _, err := lib.SaveItem(xDir, xMeta); err != nil {
		t.Fatal(err)
	}
	// Simulate pre-sanitization legacy item.json containing public Media[].Source on disk.
	xRawPath := filepath.Join(xDir, "item.json")
	xRawBytes, err := os.ReadFile(xRawPath)
	if err != nil {
		t.Fatal(err)
	}
	var xDoc map[string]any
	if err := json.Unmarshal(xRawBytes, &xDoc); err != nil {
		t.Fatal(err)
	}
	if mList, ok := xDoc["media"].([]any); ok && len(mList) > 0 {
		if m0, ok := mList[0].(map[string]any); ok {
			m0["source"] = "https://pbs.twimg.com/media/OrigXTok12345?format=jpg&name=orig"
		}
	}
	xPatched, err := json.MarshalIndent(xDoc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(xRawPath, xPatched, 0o600); err != nil {
		t.Fatal(err)
	}

	// 4a: Remote swapped image (same dims, different pbs.twimg.com token) -> conflict!
	xSwapPlan := WorkDownloadPlan{
		Site: site.X, Kind: "dynamic", TargetID: "1995004",
		AuthorUID: "1000000002", AuthorName: "X作者", Title: "旧X帖", Desc: "旧X帖正文",
		Transport: xTr,
		Pages: []PlannedNotePage{
			{
				Index: 1, Kind: "image", MediaID: "3_1995004_swap",
				ImageURLs: []string{"https://pbs.twimg.com/media/SwapXTok99999?format=jpg&name=orig", srv.URL + "/media/SwapXTok99999"},
				Width:     80, Height: 60,
			},
		},
	}
	t4a, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: "1995004", Source: "queue", Plan: &xSwapPlan})
	if err != nil {
		t.Fatalf("EnqueueXWork case4a: %v", err)
	}
	done4a := waitForTaskTerminal(t, mgr, t4a.TaskID, 10*time.Second)
	if done4a.Status != "failed" || done4a.ErrorKind != "conflict" {
		t.Fatalf("case4a expected conflict after offline X derivation, got status=%s kind=%s msg=%s", done4a.Status, done4a.ErrorKind, done4a.ErrorMessage)
	}
	got4a, err := os.ReadFile(filepath.Join(xDir, "images", "01.jpg"))
	if err != nil || !bytes.Equal(got4a, imgOrig1) {
		t.Fatalf("case4a local images/01.jpg was modified! err=%v", err)
	}

	// 4b: Matching remote URL token + pure addition of 2nd image -> succeeds, preserves slot 1, upgrades MediaID to 3_1995004!
	xAddPlan := WorkDownloadPlan{
		Site: site.X, Kind: "dynamic", TargetID: "1995004",
		AuthorUID: "1000000002", AuthorName: "X作者", Title: "旧X帖", Desc: "旧X帖正文",
		Transport: xTr,
		Pages: []PlannedNotePage{
			{
				Index: 1, Kind: "image", MediaID: "3_1995004",
				ImageURLs: []string{srv.URL + "/media/OrigXTok12345", "https://pbs.twimg.com/media/OrigXTok12345?format=jpg&name=orig"},
				Width:     80, Height: 60,
			},
			{
				Index: 2, Kind: "image", MediaID: "3_1995005",
				ImageURLs: []string{srv.URL + "/added2.jpg"},
				Width:     96, Height: 72,
			},
		},
	}
	t4b, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: "1995004", Source: "queue", Plan: &xAddPlan})
	if err != nil {
		t.Fatalf("EnqueueXWork case4b: %v", err)
	}
	done4b := waitForTaskTerminal(t, mgr, t4b.TaskID, 10*time.Second)
	if done4b.Status != "completed" {
		t.Fatalf("case4b expected matching derived X token + addition to complete, got status=%s kind=%s msg=%s", done4b.Status, done4b.ErrorKind, done4b.ErrorMessage)
	}
	saved4b, ok, err := lib.GetItem("x:dynamic:1995004")
	if err != nil || !ok || len(saved4b.NotePages) != 2 {
		t.Fatalf("case4b unexpected saved item: ok=%v err=%v pages=%+v", ok, err, saved4b.NotePages)
	}
	if saved4b.NotePages[0].MediaID != "3_1995004" || saved4b.NotePages[1].MediaID != "3_1995005" {
		t.Fatalf("case4b expected X derived token upgraded to GraphQL MediaKey, got %+v", saved4b.NotePages)
	}

	mu.Lock()
	conflictCount := len(conflicts)
	mu.Unlock()
	if conflictCount < 3 {
		t.Fatalf("expected at least 3 conflict notices emitted (cases 1, 3, 4a), got %d", conflictCount)
	}
}
